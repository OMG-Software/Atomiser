package admin_test

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/OMG-Software/Atomiser/internal/config"
	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/roles"
	"github.com/OMG-Software/Atomiser/internal/security"
	"github.com/OMG-Software/Atomiser/internal/testutil"
	"github.com/OMG-Software/Atomiser/internal/web"
)

const future = "2999-01-01T00:00:00.000000+00:00"

func TestRoleRanking(t *testing.T) {
	order := []string{"superuser", roles.Member, roles.Admin, roles.Configurator}
	for i, have := range order {
		for j, need := range order {
			if got, want := roles.Has(have, need), i > 0 && j > 0 && i >= j; got != want {
				t.Errorf("Has(%q, %q) = %v", have, need, got)
			}
		}
	}
}

func TestPageAccess(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	clients := map[string]*testutil.Client{}
	for _, role := range []string{roles.Member, roles.Admin, roles.Configurator} {
		clients[role] = h.LoginAs(h.CreateUser(role+"@example.com", role))
	}
	for _, path := range []string{"/admin/", "/admin/users", "/admin/videos", "/admin/audit"} {
		clients[roles.Member].Get(path).Want(t, http.StatusForbidden)
		clients[roles.Admin].Get(path).Want(t, http.StatusOK)
		clients[roles.Configurator].Get(path).Want(t, http.StatusOK)
	}
	clients[roles.Member].Get("/admin/settings").Want(t, http.StatusForbidden)
	clients[roles.Admin].Get("/admin/settings").Want(t, http.StatusForbidden)
	clients[roles.Configurator].Get("/admin/settings").Want(t, http.StatusOK)

	if loc := clients[roles.Admin].Get("/admin").Want(t, http.StatusSeeOther).Header.Get("Location"); loc != "/admin/" {
		t.Errorf("/admin redirects to %q", loc)
	}
}

// Every POST route refuses a missing or wrong token, even for the most
// privileged user and before looking at anything else in the request.
func TestCSRFRequired(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	c := h.LoginAs(h.CreateUser("config@example.com", roles.Configurator))
	member := h.CreateUser("member@example.com", roles.Member)
	user := fmt.Sprintf("/admin/users/%d", member.ID)
	for _, path := range []string{user + "/role", user + "/delete", user + "/logout", user + "/reset-password",
		"/admin/users/999/delete", "/admin/videos/none/retry", "/admin/videos/none/delete", "/admin/settings"} {
		for _, token := range []string{"", "wrong"} {
			c.Post(path, url.Values{"csrf": {token}, "role": {"admin"}, "site_title": {"X"}}).Want(t, http.StatusForbidden)
		}
	}
	if h.Int("SELECT COUNT(*) FROM users WHERE role = 'member'") != 1 || h.Int("SELECT COUNT(*) FROM audit_log") != 0 {
		t.Error("a request without a token had an effect")
	}
}

// The whole authorisation matrix for actions on users.
func TestUserActionMatrix(t *testing.T) {
	t.Parallel()
	const ok, shown, bad, no, gone = 303, 200, 400, 403, 404
	targets := []string{"member", "admin", "configurator", "bootstrap", "self", "missing", "malformed"}
	matrix := []struct {
		action, actor string
		want          [7]int // in the order of targets
	}{
		{"role", "member", [7]int{no, no, no, no, no, no, no}},
		{"role", "admin", [7]int{no, no, no, no, no, no, no}},
		{"role", "configurator", [7]int{ok, ok, no, no, no, gone, gone}},
		{"role", "bootstrap", [7]int{ok, ok, no, no, no, gone, gone}},

		{"delete", "member", [7]int{no, no, no, no, no, no, no}},
		{"delete", "admin", [7]int{ok, ok, no, no, bad, gone, gone}},
		{"delete", "configurator", [7]int{ok, ok, ok, no, bad, gone, gone}},
		{"delete", "bootstrap", [7]int{ok, ok, ok, no, no, gone, gone}},

		{"logout", "member", [7]int{no, no, no, no, no, no, no}},
		{"logout", "admin", [7]int{ok, ok, no, no, ok, gone, gone}},
		{"logout", "configurator", [7]int{ok, ok, ok, ok, ok, gone, gone}},
		{"logout", "bootstrap", [7]int{ok, ok, ok, ok, ok, gone, gone}},

		{"reset-password", "member", [7]int{no, no, no, no, no, no, no}},
		{"reset-password", "admin", [7]int{shown, shown, no, no, bad, gone, gone}},
		{"reset-password", "configurator", [7]int{shown, shown, shown, no, bad, gone, gone}},
		{"reset-password", "bootstrap", [7]int{shown, shown, shown, no, no, gone, gone}},
	}

	h := testutil.New(t)
	boot := h.CreateUser("boot@example.com", roles.Configurator)
	h.Exec("UPDATE users SET is_bootstrap = 1 WHERE id = ?", boot.ID)
	n := 0
	person := func(kind string) testutil.User {
		if kind == "bootstrap" {
			return boot
		}
		n++
		return h.CreateUser(fmt.Sprintf("%s%d@example.com", kind, n), kind)
	}
	// Everything the four actions can change about a user.
	state := func(id int64) string {
		return h.Text(`SELECT group_concat(role || password_hash || (SELECT COUNT(*) FROM sessions s WHERE s.user_id = u.id))
			FROM users u WHERE id = ?`, id)
	}

	for _, row := range matrix {
		for i, kind := range targets {
			actor := person(row.actor)
			c := h.LoginAs(actor)
			var id string
			var target testutil.User
			switch kind {
			case "self":
				target = actor
			case "missing":
				id = "999999"
			case "malformed":
				id = "abc"
			default:
				target = person(kind)
				h.LoginAs(target)
			}
			if id == "" {
				id = fmt.Sprint(target.ID)
			}
			newRole := roles.Admin
			if kind == roles.Admin {
				newRole = roles.Member
			}
			before := state(target.ID)
			resp := c.Post("/admin/users/"+id+"/"+row.action, url.Values{"role": {newRole}})
			name := fmt.Sprintf("%s: %s -> %s", row.action, row.actor, kind)
			if resp.StatusCode != row.want[i] {
				t.Errorf("%s: status %d, want %d", name, resp.StatusCode, row.want[i])
			}
			if changed, want := state(target.ID) != before, row.want[i] < 400; changed != want {
				t.Errorf("%s: target changed = %v, want %v", name, changed, want)
			}
		}
	}
}

func TestChangeRole(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	c := h.LoginAs(h.CreateUser("config@example.com", roles.Configurator))
	member := h.CreateUser("member@example.com", roles.Member)
	path := fmt.Sprintf("/admin/users/%d/role", member.ID)

	for _, role := range []string{"", "configurator", "root"} {
		c.Post(path, url.Values{"role": {role}}).Want(t, http.StatusBadRequest)
	}
	if loc := c.Post(path, url.Values{"role": {"admin"}}).Want(t, http.StatusSeeOther).Header.Get("Location"); loc != "/admin/users" {
		t.Errorf("redirected to %q", loc)
	}
	if got := h.Text("SELECT role FROM users WHERE id = ?", member.ID); got != "admin" {
		t.Errorf("role = %q", got)
	}
	want := fmt.Sprintf("%d:member->admin", member.ID)
	if got := h.Text("SELECT target_id FROM audit_log WHERE action = 'role_changed'"); got != want {
		t.Errorf("audited %q, want %q", got, want)
	}
}

func TestResetPassword(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	c := h.LoginAs(h.CreateUser("admin@example.com", roles.Admin))
	member := h.CreateUser("member@example.com", roles.Member)
	h.LoginAs(member)
	h.Exec("UPDATE users SET totp_enabled = 1, totp_secret = 'S', locked_until = ? WHERE id = ?", future, member.ID)
	h.Exec("INSERT INTO password_resets (token_hash, user_id, expires_at) VALUES ('h', ?, ?)", member.ID, future)

	page := c.Post(fmt.Sprintf("/admin/users/%d/reset-password", member.ID), nil).Want(t, http.StatusOK)
	m := regexp.MustCompile(`<code id="new-password"[^>]*>([A-Za-z0-9]{16})</code>`).FindStringSubmatch(page.Text)
	if m == nil {
		t.Fatal("no password shown")
	}
	if cc := page.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q", cc)
	}
	if strings.Contains(page.Text, "<script>") {
		t.Error("inline script, which the CSP blocks")
	}
	if !security.VerifyPassword(t.Context(), m[1], h.Text("SELECT password_hash FROM users WHERE id = ?", member.ID)) {
		t.Error("the shown password does not work")
	}
	for what, query := range map[string]string{
		"a session survived":       "SELECT COUNT(*) FROM sessions WHERE user_id = ?",
		"still locked":             "SELECT COUNT(*) FROM users WHERE id = ? AND locked_until IS NOT NULL",
		"a reset link still works": "SELECT COUNT(*) FROM password_resets WHERE user_id = ? AND used_at IS NULL",
		"2FA was switched off":     "SELECT COUNT(*) FROM users WHERE id = ? AND NOT (totp_enabled AND totp_secret = 'S')",
	} {
		if h.Int(query, member.ID) != 0 {
			t.Error(what)
		}
	}
	if strings.Contains(h.Log.String(), m[1]) {
		t.Error("the password was logged")
	}
	if h.Int("SELECT COUNT(*) FROM audit_log WHERE action = 'password_reset'") != 1 ||
		h.Int("SELECT COUNT(*) FROM audit_log WHERE target_id LIKE '%' || ? || '%'", m[1]) != 0 {
		t.Error("audit entry missing, or it contains the password")
	}
}

func TestForceLogoutCountsLoginsOnly(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	c := h.LoginAs(h.CreateUser("admin@example.com", roles.Admin))
	member := h.CreateUser("member@example.com", roles.Member)
	h.LoginAs(member)
	h.LoginAs(member)
	h.Exec("INSERT INTO sessions (token_hash, user_id, expires_at, purpose) VALUES ('x', ?, ?, 'webauthn')", member.ID, future)

	resp := c.Post(fmt.Sprintf("/admin/users/%d/logout", member.ID), nil).Want(t, http.StatusSeeOther)
	if loc := resp.Header.Get("Location"); loc != "/admin/users?logged_out=2" {
		t.Errorf("redirected to %q", loc)
	}
	if !strings.Contains(c.Get("/admin/users?logged_out=2").Text, "Revoked 2 session(s)") {
		t.Error("no confirmation shown")
	}
}

// addVideo stores a video together with its files.
func addVideo(h *testutil.Harness, owner testutil.User, title, status string) (uuid, raw string) {
	h.T.Helper()
	uuid = fmt.Sprintf("%08d-0000-4000-8000-000000000000", h.Int("SELECT COUNT(*) FROM videos"))
	raw = filepath.Join(h.Cfg.RawDir(), uuid+".mp4")
	rendition := filepath.Join(h.Cfg.VideosDir(), uuid, "720p.mp4")
	if err := os.MkdirAll(filepath.Dir(rendition), 0o755); err != nil {
		h.T.Fatal(err)
	}
	for _, f := range []string{raw, rendition} {
		if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
			h.T.Fatal(err)
		}
	}
	id := h.Exec("INSERT INTO videos (uuid, owner_id, title, status, raw_path) VALUES (?, ?, ?, ?, ?)",
		uuid, owner.ID, title, status, raw)
	h.Exec("INSERT INTO video_renditions (video_id, label, file_path, status) VALUES (?, '720p', ?, 'ready')", id, rendition)
	return uuid, raw
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

func TestDeleteUserRemovesFiles(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	c := h.LoginAs(h.CreateUser("admin@example.com", roles.Admin))
	member := h.CreateUser("member@example.com", roles.Member)
	first, firstRaw := addVideo(h, member, "One", "ready")
	second, secondRaw := addVideo(h, member, "Two", "failed")

	c.Post(fmt.Sprintf("/admin/users/%d/delete", member.ID), nil).Want(t, http.StatusSeeOther)
	for _, path := range []string{firstRaw, secondRaw, filepath.Join(h.Cfg.VideosDir(), first), filepath.Join(h.Cfg.VideosDir(), second)} {
		if exists(path) {
			t.Errorf("%s was left behind", path)
		}
	}
	if n := h.Int("SELECT (SELECT COUNT(*) FROM users WHERE id = ?) + (SELECT COUNT(*) FROM videos)", member.ID); n != 0 {
		t.Errorf("%d rows left", n)
	}
}

// If a video cannot be deleted the user must stay, or the cascade would drop the
// rows that point at the files.
func TestDeleteUserStopsWhenAVideoCannotBeDeleted(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	c := h.LoginAs(h.CreateUser("admin@example.com", roles.Admin))
	member := h.CreateUser("member@example.com", roles.Member)
	addVideo(h, member, "Stuck", "ready")
	h.Exec("CREATE TRIGGER stuck BEFORE DELETE ON videos BEGIN SELECT RAISE(ABORT, 'stuck'); END")

	c.Post(fmt.Sprintf("/admin/users/%d/delete", member.ID), nil).Want(t, http.StatusInternalServerError)
	if h.Int("SELECT COUNT(*) FROM users WHERE id = ?", member.ID) != 1 || h.Int("SELECT COUNT(*) FROM videos") != 1 {
		t.Error("the user or the video row is gone")
	}
	if h.Int("SELECT COUNT(*) FROM audit_log WHERE action = 'user_deleted'") != 0 {
		t.Error("audited a deletion that did not happen")
	}
}

// Files are removed before rows, so a delete has to finish once it has begun, even
// if the browser goes away.
func TestDeleteFinishesWithoutTheBrowser(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	admin := h.LoginAs(h.CreateUser("admin@example.com", roles.Admin))
	member := h.CreateUser("member@example.com", roles.Member)
	// Makes deleting the row slow enough for the browser to leave in the middle.
	h.Exec(`CREATE TRIGGER slow BEFORE DELETE ON videos BEGIN
		SELECT (WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 300000) SELECT MAX(i) FROM n); END`)
	for _, what := range []string{"video", "user"} {
		uuid, raw := addVideo(h, member, "Clip", "ready")
		path := "/admin/videos/" + uuid + "/delete"
		if what == "user" {
			path = fmt.Sprintf("/admin/users/%d/delete", member.ID)
		}
		ctx, cancel := context.WithCancel(t.Context())
		req := httptest.NewRequestWithContext(ctx, "POST", path, strings.NewReader("csrf="+url.QueryEscape(admin.CSRF())))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		for _, name := range []string{web.CSRFCookie, web.SessionCookie} {
			req.AddCookie(&http.Cookie{Name: name, Value: admin.Cookie(name)})
		}
		done := make(chan struct{})
		go func() { h.App.Handler.ServeHTTP(httptest.NewRecorder(), req); close(done) }()
		for deadline := time.Now().Add(10 * time.Second); exists(raw) && time.Now().Before(deadline); {
			time.Sleep(100 * time.Microsecond)
		}
		cancel()
		<-done
		if exists(raw) || h.Int("SELECT COUNT(*) FROM videos") != 0 || h.Int("SELECT COUNT(*) FROM audit_log WHERE action = ?", what+"_deleted") != 1 {
			t.Errorf("deleting a %s stopped halfway", what)
		}
	}
	if h.Int("SELECT COUNT(*) FROM users WHERE id = ?", member.ID) != 0 {
		t.Error("the user is still there")
	}
}

func TestDeleteVideo(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	users := map[string]testutil.User{}
	for _, role := range []string{roles.Member, roles.Admin, roles.Configurator} {
		users[role] = h.CreateUser(role+"@example.com", role)
	}
	for _, tc := range []struct {
		actor, owner string
		want         int
	}{
		{roles.Member, roles.Member, 403},
		{roles.Admin, roles.Member, 303},
		{roles.Admin, roles.Admin, 303},
		{roles.Admin, roles.Configurator, 403},
		{roles.Configurator, roles.Admin, 303},
		{roles.Configurator, roles.Configurator, 303},
	} {
		uuid, raw := addVideo(h, users[tc.owner], "Clip", "ready")
		resp := h.LoginAs(users[tc.actor]).Post("/admin/videos/"+uuid+"/delete", nil)
		if resp.StatusCode != tc.want || exists(raw) != (tc.want != 303) {
			t.Errorf("%s deleting a %s's video: status %d, want %d; file exists: %v", tc.actor, tc.owner, resp.StatusCode, tc.want, exists(raw))
		}
		h.Exec("UPDATE videos SET uuid = 'old-' || id WHERE uuid = ?", uuid)
	}
	h.LoginAs(users[roles.Admin]).Post("/admin/videos/does-not-exist/delete", nil).Want(t, http.StatusNotFound)
}

func TestRetry(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	member := h.CreateUser("member@example.com", roles.Member)
	c := h.LoginAs(h.CreateUser("admin@example.com", roles.Admin))
	uuid, _ := addVideo(h, member, "Broken", "failed")
	path := "/admin/videos/" + uuid + "/retry"

	h.LoginAs(member).Post(path, nil).Want(t, http.StatusForbidden)
	c.Post(path, nil).Want(t, http.StatusSeeOther)
	if h.Int("SELECT COUNT(*) FROM transcode_jobs WHERE status = 'queued'") != 1 {
		t.Error("nothing queued")
	}
	if text := c.Post(path, nil).Want(t, http.StatusBadRequest).Text; !strings.Contains(text, "already queued") {
		t.Error("a second retry is not explained")
	}
	c.Post("/admin/videos/none/retry", nil).Want(t, http.StatusNotFound)

	h.Exec("DELETE FROM transcode_jobs")
	h.Exec("UPDATE videos SET raw_path = NULL")
	if text := c.Post(path, nil).Want(t, http.StatusBadRequest).Text; !strings.Contains(text, "no longer on disk") {
		t.Error("a purged original is not explained")
	}
}

func TestRetryKeepsAPlayableVideoOnline(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	admin := h.CreateUser("admin@example.com", roles.Admin)
	c := h.LoginAs(admin)
	uuid, _ := addVideo(h, admin, "Clip", "ready")
	path := "/admin/videos/" + uuid + "/retry"
	if text := c.Post(path, nil).Want(t, http.StatusBadRequest).Text; !strings.Contains(text, "nothing to retry") {
		t.Error("a complete video is not explained")
	}
	h.Exec("INSERT INTO video_renditions (video_id, label, file_path, status) SELECT id, '480p', '', 'failed' FROM videos")

	list := func() string { t.Helper(); return c.Get("/admin/videos").Want(t, http.StatusOK).Text }
	if page := list(); !strings.Contains(page, ">incomplete<") || strings.Contains(page, ">retrying<") || !strings.Contains(page, path) {
		t.Error("the missing quality is not offered for a retry")
	}
	if to := c.Post(path, nil).Want(t, http.StatusSeeOther).Header.Get("Location"); to != "/admin/videos" {
		t.Errorf("sent to %s, where the video is not listed", to)
	}
	if h.Text("SELECT status FROM videos") != "ready" {
		t.Error("the video went offline")
	}
	if page := list(); strings.Contains(page, ">incomplete<") || !strings.Contains(page, ">retrying<") || strings.Contains(page, path) {
		t.Error("the list does not show that the retry is under way")
	}
}

func TestVideoStatusFilter(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	admin := h.CreateUser("admin@example.com", roles.Admin)
	c := h.LoginAs(admin)
	uuid, _ := addVideo(h, admin, "Broken <video>", "failed")
	h.Exec("INSERT INTO transcode_jobs (video_id, status, last_error) SELECT id, 'failed', 'ffmpeg \"exploded\"' FROM videos WHERE uuid = ?", uuid)

	for query, listed := range map[string]bool{"": true, "?status=": true, "?status=failed": true, "?status=ready": false, "?status=%25": false} {
		if got := strings.Contains(c.Get("/admin/videos"+query).Want(t, http.StatusOK).Text, "Broken &lt;video&gt;"); got != listed {
			t.Errorf("%q: listed = %v", query, got)
		}
	}
	page := c.Get("/admin/videos?status=failed").Text
	if !strings.Contains(page, `<option value="failed" selected>`) || !strings.Contains(html.UnescapeString(page), `ffmpeg "exploded"`) {
		t.Error("filter not kept, or the job error is missing")
	}
}

func stat(t *testing.T, page, label string) string {
	t.Helper()
	m := regexp.MustCompile(`<span class="stat-value"[^>]*>([^<]*)</span>\s*<span class="stat-label">` + label + `</span>`).FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("no %q tile", label)
	}
	return m[1]
}

func TestDashboardNumbers(t *testing.T) {
	t.Parallel()
	h := testutil.New(t, testutil.WithMail("127.0.0.1", 1))
	admin := h.CreateUser("admin@example.com", roles.Admin)
	c := h.LoginAs(admin)

	const mb = 1 << 20
	video := func(status string, raw, size any) int64 {
		return h.Exec("INSERT INTO videos (uuid, owner_id, title, status, raw_path, raw_size_bytes) VALUES (hex(randomblob(8)), ?, 'V', ?, ?, ?)",
			admin.ID, status, raw, size)
	}
	kept := video("ready", "/raw/a.mp4", mb)
	video("processing", nil, 100*mb)     // original purged: must not count
	video("failed", "/raw/old.mp4", nil) // uploaded before sizes were recorded
	stuck := video("uploading", "/raw/b.mp4", 0)
	for _, size := range []any{2 * mb, nil} { // old renditions have no size
		h.Exec("INSERT INTO video_renditions (video_id, label, file_path, size_bytes) VALUES (?, '720p', 'x', ?)", kept, size)
	}
	h.Exec("INSERT INTO transcode_jobs (video_id, status) VALUES (?, 'running')", stuck)
	h.Exec("INSERT INTO transcode_jobs (video_id, status, attempts, last_error) VALUES (?, 'failed', 3, 'ffmpeg exploded')", kept)

	invite := func(hash string, expires time.Time, used int, revoked any) {
		h.Exec("INSERT INTO invites (token_hash, max_uses, used_count, expires_at, revoked_at) VALUES (?, 1, ?, ?, ?)", hash, used, db.Stamp(expires), revoked)
	}
	soon := time.Now().Add(time.Hour)
	invite("live", soon, 0, nil)
	invite("expired a minute ago", time.Now().Add(-time.Minute), 0, nil)
	invite("used", soon, 1, nil)
	invite("revoked", soon, 0, db.Now())

	for i, status := range []string{"queued", "sending", "sent", "failed"} {
		h.Exec(`INSERT INTO email_queue (to_address, subject, body, status, scheduled_for, created_at)
			VALUES (?, 'S', 'B', ?, ?, ?)`, fmt.Sprintf("to%d@example.com", i), status, db.Now(), db.Now())
	}

	page := c.Get("/admin/").Want(t, http.StatusOK).Text
	for label, want := range map[string]string{
		"Users": "1", "Videos": "4", "Storage used": "3.0 MB", "Active invites": "1", "Processing": "2", "Failed": "1",
		"Subscribed": "1", "Email queued": "2", "Email sent": "1", "Email failed": "1",
	} {
		if got := stat(t, page, label); got != want {
			t.Errorf("%s = %q, want %q", label, got, want)
		}
	}
	for _, want := range []string{"1 job queued", "ffmpeg exploded", "to3@example.com"} {
		if !strings.Contains(page, want) {
			t.Errorf("dashboard lacks %q", want)
		}
	}
	if strings.Contains(page, "SITE_URL is not set") {
		t.Error("warns about SITE_URL although it is set")
	}
}

func TestDashboardWarnsWithoutSiteURL(t *testing.T) {
	t.Parallel()
	h := testutil.New(t, testutil.WithMail("127.0.0.1", 1), func(c *config.Config) { c.SiteURL = "" })
	if !strings.Contains(h.LoginAs(h.CreateUser("admin@example.com", roles.Admin)).Get("/admin/").Text, "SITE_URL is not set") {
		t.Error("no warning")
	}
}

func TestAuditLog(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	admin := h.CreateUser("admin@example.com", roles.Admin)
	c := h.LoginAs(admin)
	entry := func(user any, action, at string) {
		h.Exec("INSERT INTO audit_log (user_id, action, target_type, target_id, created_at) VALUES (?, ?, 'video', ?, ?)", user, action, "id-"+action, at)
	}
	entry(admin.ID, "login", "2024-05-01 00:00:00")
	entry(nil, "login_failed", "2024-05-02 23:59:59")
	entry(admin.ID, "odd%_&action", "2024-05-03 12:00:00")

	for query, want := range map[string][]string{
		"":                                   {"login", "login_failed", "odd%_&action"},
		"?action=login":                      {"login"},
		"?action=%25":                        nil,
		"?action=odd%25_%26action":           {"odd%_&action"},
		"?since=2024-05-02":                  {"login_failed", "odd%_&action"},
		"?until=2024-05-02":                  {"login", "login_failed"}, // the whole of that day
		"?since=2024-05-02&until=2024-05-02": {"login_failed"},
		"?user_id=" + fmt.Sprint(admin.ID):   {"login", "odd%_&action"},
		"?user_id=999":                       nil,
		// What the form submits when only the action was chosen.
		"?action=login&user_id=&since=&until=": {"login"},
	} {
		page := html.UnescapeString(c.Get("/admin/audit"+query).Want(t, http.StatusOK).Text)
		for _, action := range []string{"login", "login_failed", "odd%_&action"} {
			listed := strings.Contains(page, `">`+action+"</span>")
			if wanted := strings.Contains(" "+strings.Join(want, " ")+" ", " "+action+" "); listed != wanted {
				t.Errorf("%q: %s listed = %v", query, action, listed)
			}
		}
		if want == nil && !strings.Contains(page, "Nothing to show") {
			t.Errorf("%q: no empty state", query)
		}
	}
	for _, query := range []string{"?user_id=abc", "?page=0", "?page=x", "?page=99999999999999999999"} {
		c.Get("/admin/audit"+query).Want(t, http.StatusBadRequest)
	}
}

func TestAuditPagination(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	admin := h.CreateUser("admin@example.com", roles.Admin)
	c := h.LoginAs(admin)
	h.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 101)
		INSERT INTO audit_log (user_id, action, target_type, target_id, created_at)
		SELECT ?, 'a&b=c', 'thing', 'entry-' || i || '-', '2024-05-01 00:00:00' FROM n`, admin.ID)

	filter := fmt.Sprintf("?action=a%%26b%%3Dc&user_id=%d&since=2024-01-01&until=2024-12-31", admin.ID)
	first := c.Get("/admin/audit"+filter).Want(t, http.StatusOK).Text
	if !strings.Contains(first, "101 entries matching") || !strings.Contains(first, "Page 1 of 3") {
		t.Error("wrong totals")
	}
	if !strings.Contains(first, "entry-101-") || strings.Contains(first, "entry-51-") || strings.Contains(first, "Newer") {
		t.Error("wrong first page")
	}
	for _, want := range []string{`<option value="a&amp;b=c" selected>`, `value="2024-01-01"`, `value="2024-12-31"`} {
		if !strings.Contains(first, want) {
			t.Errorf("filter form lacks %s", want)
		}
	}
	link := regexp.MustCompile(`href="(/admin/audit\?[^"]*)">Older`).FindStringSubmatch(first)
	if link == nil {
		t.Fatal("no link to older entries")
	}
	second := c.Get(html.UnescapeString(link[1])).Want(t, http.StatusOK).Text
	if !strings.Contains(second, "Page 2 of 3") || !strings.Contains(second, "101 entries matching") || !strings.Contains(second, "entry-51-") {
		t.Errorf("following %s lost the filter", link[1])
	}
	if last := c.Get("/admin/audit" + filter + "&page=3").Text; !strings.Contains(last, "entry-1-") || strings.Contains(last, "Older") {
		t.Error("wrong last page")
	}
}

func TestSettings(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	c := h.LoginAs(h.CreateUser("config@example.com", roles.Configurator))
	admin := h.LoginAs(h.CreateUser("admin@example.com", roles.Admin))
	title := func(s string) url.Values { return url.Values{"site_title": {s}} }

	admin.Post("/admin/settings", title("Hacked")).Want(t, http.StatusForbidden)
	for _, bad := range []string{"", "   ", strings.Repeat("x", 121)} {
		c.Post("/admin/settings", title(bad)).Want(t, http.StatusBadRequest)
	}
	longest := strings.Repeat("é", 119) + "&"
	resp := c.Post("/admin/settings", title(" "+longest+" ")).Want(t, http.StatusSeeOther)
	if loc := resp.Header.Get("Location"); loc != "/admin/settings?success=1" {
		t.Errorf("redirected to %q", loc)
	}
	page := html.UnescapeString(c.Get("/admin/settings?success=1").Text)
	if !strings.Contains(page, `value="`+longest+`"`) || !strings.Contains(page, "Saved successfully") {
		t.Error("new title not shown")
	}
}

func TestUserListToleratesOldRows(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	c := h.LoginAs(h.CreateUser("admin@example.com", roles.Admin))
	h.Exec("INSERT INTO users (email, password_hash, role) VALUES ('nameless@example.com', 'x', 'member')")
	for _, path := range []string{"/admin/users", "/admin/"} {
		if !strings.Contains(c.Get(path).Want(t, http.StatusOK).Text, "nameless@example.com") {
			t.Errorf("%s lacks the user", path)
		}
	}
}
