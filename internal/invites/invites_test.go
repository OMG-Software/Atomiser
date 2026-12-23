package invites_test

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/OMG-Software/Atomiser/internal/config"
	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/mail/mailtest"
	"github.com/OMG-Software/Atomiser/internal/roles"
	"github.com/OMG-Software/Atomiser/internal/security"
	"github.com/OMG-Software/Atomiser/internal/testutil"
)

func setup(t *testing.T, configure ...func(*config.Config)) (*testutil.Harness, *testutil.Client) {
	t.Helper()
	t.Parallel()
	h := testutil.New(t, configure...)
	return h, h.LoginAs(h.CreateUser("admin@example.com", roles.Admin))
}

// shownLink returns the invite link on the page and its token.
func shownLink(t *testing.T, page string) (link, token string) {
	t.Helper()
	m := regexp.MustCompile(`>(https?://[^<]*/auth/register\?token=([\w-]+))</code>`).FindStringSubmatch(page)
	if m == nil {
		t.Fatal("no invite link shown")
	}
	return m[1], m[2]
}

func TestAccess(t *testing.T) {
	h, admin := setup(t)
	member := h.LoginAs(h.CreateUser("member@example.com", roles.Member))
	member.Get("/invites/").Want(t, http.StatusForbidden)
	member.Post("/invites/create", nil).Want(t, http.StatusForbidden)
	member.Post("/invites/1/revoke", nil).Want(t, http.StatusForbidden)

	for _, path := range []string{"/invites/create", "/invites/1/revoke"} {
		admin.Post(path, url.Values{"csrf": {""}}).Want(t, http.StatusForbidden)
	}
	if h.Int("SELECT COUNT(*) FROM invites") != 0 {
		t.Error("an invite was created")
	}
	if loc := admin.Get("/invites").Want(t, http.StatusSeeOther).Header.Get("Location"); loc != "/invites/" {
		t.Errorf("/invites redirects to %q", loc)
	}
	page := admin.Get("/invites/").Want(t, http.StatusOK).Text
	if strings.Contains(page, `name="send_to"`) || !strings.Contains(page, "Email delivery is not configured") {
		t.Error("offers email without SMTP")
	}
}

func TestCreate(t *testing.T) {
	h, c := setup(t)
	resp := c.Post("/invites/create", url.Values{"expires_hours": {"24"}, "max_uses": {"5"}, "note": {" film <club> "}}).Want(t, http.StatusOK)
	link, token := shownLink(t, resp.Text)
	if want := h.URL + "/auth/register?token=" + token; link != want {
		t.Errorf("link %q, want %q", link, want)
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Error("the page with the token may be cached")
	}
	var hash, note string
	var uses int
	var expires db.Time
	if err := h.DB.QueryRow("SELECT token_hash, note, max_uses, expires_at FROM invites").Scan(&hash, &note, &uses, &expires); err != nil {
		t.Fatal(err)
	}
	if hash != security.HashToken(token) || note != "film <club>" || uses != 5 {
		t.Errorf("stored hash %q, note %q, uses %d", hash, note, uses)
	}
	if left := time.Until(expires.Time); left < 23*time.Hour || left > 24*time.Hour {
		t.Errorf("expires in %v", left)
	}

	// The invite is listed straight away, but its token is never shown again.
	page := c.Get("/invites/").Text
	if !strings.Contains(resp.Text, "film &lt;club&gt;") || !strings.Contains(page, "1 active of 1") || strings.Contains(page, token) {
		t.Error("wrong list")
	}
	if strings.Contains(h.Log.String(), token) {
		t.Error("the token was logged")
	}
}

func TestLimits(t *testing.T) {
	h, c := setup(t)
	for _, tc := range []struct {
		hours, uses         string
		wantHours, wantUses int
	}{
		{"", "", 48, 1}, {"0", "0", 1, 1}, {"-5", "-5", 1, 1}, {"168", "25", 168, 25}, {"999", "9999", 168, 25},
	} {
		c.Post("/invites/create", url.Values{"expires_hours": {tc.hours}, "max_uses": {tc.uses}, "note": {strings.Repeat("é", 300)}}).Want(t, http.StatusOK)
		var uses int
		var note string
		var expires db.Time
		if err := h.DB.QueryRow("SELECT max_uses, note, expires_at FROM invites ORDER BY id DESC LIMIT 1").Scan(&uses, &note, &expires); err != nil {
			t.Fatal(err)
		}
		if hours := int(time.Until(expires.Time).Round(time.Hour).Hours()); hours != tc.wantHours || uses != tc.wantUses {
			t.Errorf("%q hours, %q uses: stored %d and %d", tc.hours, tc.uses, hours, uses)
		}
		if note != strings.Repeat("é", 200) {
			t.Errorf("note is %d bytes", len(note))
		}
	}
	c.Post("/invites/create", url.Values{"expires_hours": {"soon"}}).Want(t, http.StatusBadRequest)
}

func TestListStatusAndRevoke(t *testing.T) {
	h, c := setup(t)
	add := func(name string, expires time.Time, used int, revoked any) int64 {
		return h.Exec("INSERT INTO invites (token_hash, note, max_uses, used_count, expires_at, revoked_at) VALUES (?, ?, 1, ?, ?, ?)",
			name, name, used, db.Stamp(expires), revoked)
	}
	soon, past := time.Now().Add(time.Hour), time.Now().Add(-time.Minute)
	live := add("live", soon, 0, nil)
	add("lapsed", past, 0, nil)
	add("spent", past, 1, nil)
	old := add("withdrawn", past, 1, "2024-01-01T00:00:00+00:00")

	page := c.Get("/invites/").Want(t, http.StatusOK).Text
	for note, status := range map[string]string{"live": "Active", "lapsed": "Expired", "spent": "Fully used", "withdrawn": "Revoked"} {
		if !regexp.MustCompile(`<td>` + note + `</td>\s*<td>\s*<span class="badge badge-\w+">` + status + `</span>`).MatchString(page) {
			t.Errorf("%s is not listed as %s", note, status)
		}
	}
	if strings.Count(page, "/revoke") != 1 {
		t.Error("only the live invite should be revocable")
	}

	for _, id := range []int64{live, old} {
		resp := c.Post(fmt.Sprintf("/invites/%d/revoke", id), nil).Want(t, http.StatusSeeOther)
		if loc := resp.Header.Get("Location"); loc != "/invites/?revoked=1" {
			t.Errorf("redirected to %q", loc)
		}
	}
	if h.Int("SELECT COUNT(*) FROM invites WHERE revoked_at IS NULL AND id = ?", live) != 0 {
		t.Error("not revoked")
	}
	if h.Int("SELECT COUNT(*) FROM invites WHERE revoked_at LIKE '2024%'") != 1 {
		t.Error("the original revocation time was overwritten")
	}
	c.Post("/invites/99999/revoke", nil).Want(t, http.StatusNotFound)
	c.Post("/invites/abc/revoke", nil).Want(t, http.StatusNotFound)
}

func TestEmailInvite(t *testing.T) {
	srv := mailtest.New(t, mailtest.Options{})
	h, c := setup(t, testutil.WithMail(srv.Host, srv.Port))
	page := c.Post("/invites/create", url.Values{"send_to": {" Friend@Example.com "}}).Want(t, http.StatusOK).Text
	if !strings.Contains(page, "Invite emailed to friend@example.com.") {
		t.Fatal("no confirmation")
	}
	link, _ := shownLink(t, page)
	messages := srv.Messages()
	if len(messages) != 1 || messages[0].To != "friend@example.com" {
		t.Fatalf("sent %v", srv.Recipients())
	}
	if _, body := messages[0].Parse(t); !strings.HasPrefix(link, "https://videos.example.com/") || !strings.Contains(body, link+"\n") {
		t.Errorf("message lacks %q:\n%s", link, body)
	}
	if h.Int("SELECT COUNT(*) FROM audit_log WHERE action IN ('invite_created', 'invite_emailed')") != 2 {
		t.Error("not audited")
	}
}

// The link for the screen may use the request's Host; one for an email may not.
func TestEmailRefusedWithoutSiteURL(t *testing.T) {
	srv := mailtest.New(t, mailtest.Options{})
	h, c := setup(t, testutil.WithMail(srv.Host, srv.Port), func(cfg *config.Config) { cfg.SiteURL = "" })
	page := c.Post("/invites/create", url.Values{"send_to": {"friend@example.com"}}).Want(t, http.StatusOK).Text
	if link, _ := shownLink(t, page); !strings.HasPrefix(link, h.URL) {
		t.Errorf("shown link is %q", link)
	}
	if !strings.Contains(page, "SITE_URL is not set") {
		t.Error("not explained")
	}
	if len(srv.Commands()) != 0 || h.Int("SELECT COUNT(*) FROM audit_log WHERE action = 'invite_emailed'") != 0 {
		t.Error("an email was sent")
	}
}

func TestEmailFailureStillShowsLink(t *testing.T) {
	h, c := setup(t, testutil.WithMail("127.0.0.1", 1))
	page := c.Post("/invites/create", url.Values{"send_to": {"friend@example.com"}}).Want(t, http.StatusOK).Text
	shownLink(t, page)
	if !strings.Contains(page, "the email could not be sent") || h.Int("SELECT COUNT(*) FROM audit_log WHERE action = 'invite_emailed'") != 0 {
		t.Error("the failure is not reported")
	}
}

func TestSendToWithoutSMTP(t *testing.T) {
	_, c := setup(t)
	page := c.Post("/invites/create", url.Values{"send_to": {"friend@example.com"}}).Want(t, http.StatusOK).Text
	shownLink(t, page)
	if !strings.Contains(page, "Email is not configured on this server") {
		t.Error("not explained")
	}
}
