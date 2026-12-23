package server_test

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"

	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/testutil"
	"github.com/OMG-Software/Atomiser/internal/web"
)

// Values stored in the fixtures; see internal/db/testdata.
const (
	legacyPassword = "LegacyPass12345"
	legacySession  = "legacy-session-token"
	legacyInvite   = "legacy-invite-token-0001"
	legacyTOTP     = "JBSWY3DPEHPK3PXP"
	publicVideo    = "c871d0aa-a567-49c8-9eca-d01430e1ad3d"
	privateVideo   = "c939668a-3021-4c78-b84d-aeeb70170482"
	pendingVideo   = "396736a5-78d4-4738-9d1f-7976efaffb4c"
)

// upgraded starts the application on a database written by a Python release.
func upgraded(t *testing.T, fixture string) *testutil.Harness {
	t.Helper()
	cfg := testutil.Config(t)
	script, err := os.ReadFile(filepath.Join("..", "db", "testdata", fixture))
	if err != nil {
		t.Fatal(err)
	}
	conn := testutil.OpenDB(t, cfg.DatabasePath)
	if _, err := conn.Exec(strings.ReplaceAll(string(script), "@UPLOADS@", cfg.UploadDir)); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(t.Context(), conn); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{publicVideo, privateVideo} {
		dir := filepath.Join(cfg.VideosDir(), id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"720p.mp4", "480p.mp4", "360p.mp4", "poster.jpg"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("bytes of "+name), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	return testutil.Start(t, cfg, conn)
}

func TestUpgradedPasswordLogin(t *testing.T) {
	for _, fixture := range []string{"python_first.sql", "python_final.sql"} {
		h := upgraded(t, fixture)
		c := h.Client()
		c.Post("/auth/login", url.Values{"email": {"Owner@Example.com"}, "password": {legacyPassword}, "next": {"/admin/"}}).Want(t, http.StatusSeeOther)
		for _, page := range []string{"/", "/profile", "/admin/", "/admin/users", "/admin/videos", "/admin/audit", "/invites/", "/admin/settings", "/videos/" + pendingVideo} {
			c.Get(page).Want(t, http.StatusOK)
		}
	}
}

func TestUpgradedSessionStaysSignedIn(t *testing.T) {
	c := upgraded(t, "python_final.sql").Client()
	c.SetCookie(web.SessionCookie, legacySession)
	page := c.Get("/").Want(t, http.StatusOK).Text
	for _, want := range []string{"Legacy Títle", "Legacy public"} {
		if !strings.Contains(page, want) {
			t.Errorf("feed lacks %q", want)
		}
	}
	if strings.Contains(page, "Legacy private") {
		t.Error("feed shows a private video")
	}
	c.Get("/videos/"+privateVideo).Want(t, http.StatusForbidden)
}

func TestUpgradedTOTPLogin(t *testing.T) {
	c := upgraded(t, "python_final.sql").Client()
	form := url.Values{"email": {"member@example.com"}, "password": {legacyPassword}}
	c.Post("/auth/login", form).Want(t, http.StatusUnauthorized)
	code, err := totp.GenerateCode(legacyTOTP, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	form.Set("totp_code", code)
	c.Post("/auth/login", form).Want(t, http.StatusSeeOther)
}

func TestUpgradedInviteStillWorks(t *testing.T) {
	c := upgraded(t, "python_final.sql").Client()
	c.Post("/auth/register", url.Values{
		"token": {legacyInvite}, "email": {"new@example.com"}, "password": {"BrandNewPass123"}, "display_name": {"New"},
	}).Want(t, http.StatusSeeOther)
	c.Get("/").Want(t, http.StatusOK)
}

func TestUpgradedVideosPlay(t *testing.T) {
	c := upgraded(t, "python_final.sql").Client()
	c.SetCookie(web.SessionCookie, legacySession)
	page := c.Get("/videos/"+publicVideo).Want(t, http.StatusOK).Text
	// Python never stored rendition heights, so quality order comes from the label.
	hi, mid, lo := strings.Index(page, "720p.mp4"), strings.Index(page, `value="/stream/`+publicVideo+`/480p.mp4`), strings.Index(page, `value="/stream/`+publicVideo+`/360p.mp4`)
	if hi < 0 || mid < hi || lo < mid {
		t.Errorf("renditions out of order: %d %d %d", hi, mid, lo)
	}
	if got := c.Get("/stream/"+publicVideo+"/480p.mp4").Want(t, http.StatusOK).Text; got != "bytes of 480p.mp4" {
		t.Errorf("streamed %q", got)
	}
	c.Get("/thumb/"+publicVideo).Want(t, http.StatusOK)
	c.Get("/stream/"+privateVideo+"/480p.mp4").Want(t, http.StatusForbidden)
}

// A video the Python app queued, or stranded without a job, is finished by Go.
func TestUpgradedPendingVideoIsTranscoded(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}
	for _, fixture := range []string{"python_first.sql", "python_final.sql"} {
		t.Run(fixture, func(t *testing.T) {
			t.Parallel()
			h := upgraded(t, fixture)
			raw := filepath.Join(h.Cfg.RawDir(), pendingVideo+".mp4")
			clip := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=d=1:s=160x120", "-c:v", "libopenh264", raw)
			if out, err := clip.CombinedOutput(); err != nil {
				t.Skipf("cannot make a test clip: %v %s", err, out)
			}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- h.App.Jobs.Run(ctx) }()
			defer func() { cancel(); <-done }()

			for deadline := time.Now().Add(40 * time.Second); ; time.Sleep(50 * time.Millisecond) {
				status := h.Text("SELECT status FROM videos WHERE uuid = ?", pendingVideo)
				if status == "ready" {
					return
				}
				if status == "failed" || time.Now().After(deadline) {
					t.Fatalf("status %q", status)
				}
			}
		})
	}
}

// Anything Go writes must stay readable by the Python release, which parses
// timestamps with datetime.fromisoformat and compares them as strings.
func TestUpgradedDatabaseCanRollBack(t *testing.T) {
	h := upgraded(t, "python_final.sql")
	c := h.Client()
	c.Post("/auth/login", url.Values{"email": {"owner@example.com"}, "password": {"wrong"}}).Want(t, http.StatusUnauthorized)
	c.Post("/auth/login", url.Values{"email": {"owner@example.com"}, "password": {legacyPassword}}).Want(t, http.StatusSeeOther)
	c.Get("/").Want(t, http.StatusOK)
	const format = "____-__-__T__:__:__.______+00:00"
	for _, q := range []string{
		"SELECT COUNT(*) FROM sessions WHERE expires_at NOT LIKE ? AND expires_at NOT LIKE '2999%'",
		"SELECT COUNT(*) FROM sessions WHERE last_used_at NOT LIKE ?",
		"SELECT COUNT(*) FROM login_attempts WHERE created_at NOT LIKE ?",
	} {
		if n := h.Int(q, format); n != 0 {
			t.Errorf("%d rows not in Python's format: %s", n, q)
		}
	}
}

func TestEveryRouteNeedsLogin(t *testing.T) {
	h := testutil.New(t)
	c := h.Client()
	for _, path := range []string{"/", "/upload", "/profile", "/u/1", "/admin/", "/admin/users", "/admin/videos", "/admin/audit",
		"/invites/", "/admin/settings", "/videos/x", "/videos/x/status", "/stream/x/720p.mp4", "/thumb/x", "/auth/totp/setup", "/auth/passkeys"} {
		if loc := c.Get(path).Want(t, http.StatusSeeOther).Header.Get("Location"); !strings.HasPrefix(loc, "/auth/login?next=/") {
			t.Errorf("%s redirects to %q", path, loc)
		}
	}
	c.Get("/healthz").Want(t, http.StatusOK)
}

func TestTrailingSlash(t *testing.T) {
	h := testutil.New(t)
	c := h.LoginAs(h.CreateUser("c@example.com", "configurator"))
	for path, want := range map[string]string{
		"/profile/": "/profile", "/admin/users/": "/admin/users", "/auth/login/?next=/x": "/auth/login?next=/x",
		"/auth/login/?next=//evil.example": "/",
		"/nowhere/":                        "", "/%5Cevil.example/": "",
	} {
		resp := c.Get(path)
		if got := resp.Header.Get("Location"); got != want || (want == "") != (resp.StatusCode == http.StatusNotFound) {
			t.Errorf("%s: %d to %q, want %q", path, resp.StatusCode, got, want)
		}
	}
	c.Post("/profile/", nil).Want(t, http.StatusNotFound)
}
