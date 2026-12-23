package users_test

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/OMG-Software/Atomiser/internal/roles"
	"github.com/OMG-Software/Atomiser/internal/security"
	"github.com/OMG-Software/Atomiser/internal/testutil"
	"github.com/OMG-Software/Atomiser/internal/web"
)

const future = "2999-01-01T00:00:00.000000+00:00"

func setup(t *testing.T) (*testutil.Harness, testutil.User, *testutil.Client) {
	t.Helper()
	t.Parallel()
	h := testutil.New(t)
	user := h.CreateUser("member@example.com", roles.Member)
	return h, user, h.LoginAs(user)
}

func contains(t *testing.T, page string, wanted bool, texts ...string) {
	t.Helper()
	for _, text := range texts {
		if strings.Contains(page, text) != wanted {
			t.Errorf("page contains %q: %v, want %v", text, !wanted, wanted)
		}
	}
}

func TestCSRFRequired(t *testing.T) {
	h, user, c := setup(t)
	session := h.Int("SELECT id FROM sessions WHERE user_id = ?", user.ID)
	for _, path := range []string{"/profile", "/profile/password", "/profile/sessions/revoke-others",
		fmt.Sprintf("/profile/sessions/%d/revoke", session)} {
		c.Post(path, url.Values{"csrf": {""}, "display_name": {"Hacker"}}).Want(t, http.StatusForbidden)
	}
	if h.Text("SELECT display_name FROM users") != "member" || h.Int("SELECT COUNT(*) FROM sessions") != 1 {
		t.Error("a request without a token had an effect")
	}
}

func TestPublicProfile(t *testing.T) {
	h, user, member := setup(t)
	owner := h.CreateUser("owner@example.com", roles.Member)
	for _, v := range []struct{ title, visibility, status string }{
		{"Public clip", "site", "ready"}, {"Private clip", "private", "ready"}, {"Pending clip", "site", "processing"},
	} {
		h.Exec("INSERT INTO videos (uuid, owner_id, title, visibility, status) VALUES (hex(randomblob(8)), ?, ?, ?, ?)",
			owner.ID, v.title, v.visibility, v.status)
	}
	path := fmt.Sprintf("/u/%d", owner.ID)
	private := []string{"/profile/password", "Active sessions", "/delete", "owner@example.com"}

	page := member.Get(path).Want(t, http.StatusOK).Text
	contains(t, page, true, "Public clip", "Pending clip", `aria-label="Public clip"`)
	contains(t, page, false, "Private clip")
	contains(t, page, false, private...)

	page = h.LoginAs(h.CreateUser("admin@example.com", roles.Admin)).Get(path).Want(t, http.StatusOK).Text
	contains(t, page, true, "Public clip", "Pending clip", "Private clip")
	contains(t, page, false, private[:3]...)

	contains(t, h.LoginAs(owner).Get(path).Text, true, "Private clip", "/profile/password", "Active sessions", "/delete")

	for _, bad := range []string{"/u/99999", "/u/abc", fmt.Sprintf("/u/%dx", user.ID)} {
		member.Get(bad).Want(t, http.StatusNotFound)
	}
}

func TestNamelessProfileHidesEmail(t *testing.T) {
	h, _, member := setup(t)
	id := h.Exec("INSERT INTO users (email, password_hash, role) VALUES ('secret@example.com', 'x', 'member')")
	nameless := testutil.User{ID: id}
	path := fmt.Sprintf("/u/%d", id)
	for _, name := range []any{nil, ""} {
		h.Exec("UPDATE users SET display_name = ? WHERE id = ?", name, id)
		page := member.Get(path).Want(t, http.StatusOK).Text
		contains(t, page, false, "secret")
		contains(t, page, true, fmt.Sprintf("Member #%d", id))
		contains(t, h.LoginAs(nameless).Get("/profile").Want(t, http.StatusOK).Text, true, "secret@example.com")
	}
}

func TestUpdateProfile(t *testing.T) {
	h, user, c := setup(t)
	save := func(name string) *testutil.Response {
		return c.Post("/profile", url.Values{"display_name": {name}})
	}
	save(" <b>Dave</b> ").Want(t, http.StatusSeeOther)
	page := c.Get("/profile").Text
	contains(t, page, true, `value="&lt;b&gt;Dave&lt;/b&gt;"`)
	contains(t, page, false, "<b>Dave")

	c.Post("/profile", nil).Want(t, http.StatusBadRequest)
	save(strings.Repeat("é", 81)).Want(t, http.StatusBadRequest)
	save(strings.Repeat("é", 80)).Want(t, http.StatusSeeOther)
	save("   ").Want(t, http.StatusSeeOther)
	if got := h.Text("SELECT display_name FROM users WHERE id = ?", user.ID); got != "" {
		t.Errorf("display_name = %q", got)
	}
}

// Without mail the form has no checkbox, so its absence is not a choice.
func TestSavingWithoutMailKeepsSubscription(t *testing.T) {
	h, _, c := setup(t)
	page := c.Get("/profile").Want(t, http.StatusOK).Text
	contains(t, page, false, `name="notify_new_videos"`)
	contains(t, page, true, "not configured to send email")
	c.Post("/profile", url.Values{"display_name": {"Dave"}}).Want(t, http.StatusSeeOther)
	if h.Int("SELECT notify_new_videos FROM users") != 1 {
		t.Error("silently unsubscribed")
	}
}

func TestNotificationPreference(t *testing.T) {
	t.Parallel()
	h := testutil.New(t, testutil.WithMail("127.0.0.1", 1))
	user := h.CreateUser("member@example.com", roles.Member)
	c := h.LoginAs(user)
	// Your own public page has the same form, so it needs the same data.
	for _, path := range []string{"/profile", fmt.Sprintf("/u/%d", user.ID)} {
		contains(t, c.Get(path).Text, true, `name="notify_new_videos"`, "checked")
	}
	c.Post("/profile", url.Values{"display_name": {"Dave"}}).Want(t, http.StatusSeeOther)
	if h.Int("SELECT notify_new_videos FROM users") != 0 {
		t.Error("still subscribed")
	}
	contains(t, c.Get("/profile").Text, false, "checked")
	c.Post("/profile", url.Values{"display_name": {"Dave"}, "notify_new_videos": {"1"}}).Want(t, http.StatusSeeOther)
	if h.Int("SELECT notify_new_videos FROM users") != 1 {
		t.Error("not subscribed again")
	}
}

func TestChangePasswordRejected(t *testing.T) {
	h, _, c := setup(t)
	const good = "NewMemberPass123456"
	for _, tc := range []struct{ current, password, confirm, want string }{
		{"totally-wrong", good, good, "Current password is incorrect"},
		{"", "", "", "Current password is incorrect"},
		{testutil.Password, good, good + "x", "do not match"},
		{testutil.Password, testutil.Password, testutil.Password, "different from your current"},
		{testutil.Password, "short1", "short1", "at least 12 characters"},
		{testutil.Password, strings.Repeat("a1", 65), strings.Repeat("a1", 65), "at most 128 characters"},
	} {
		page := c.Post("/profile/password", url.Values{
			"current_password": {tc.current}, "new_password": {tc.password}, "confirm_password": {tc.confirm},
		}).Want(t, http.StatusBadRequest).Text
		contains(t, page, true, tc.want)
		// The message is inside a collapsible section, which has to be open.
		before, _, _ := strings.Cut(page, tc.want)
		section := before[strings.LastIndex(before, "<details"):]
		if tag, _, _ := strings.Cut(section, ">"); !strings.HasSuffix(tag, " open") {
			t.Errorf("%q is hidden in a closed section", tc.want)
		}
	}
	if !security.VerifyPassword(t.Context(), testutil.Password, h.Text("SELECT password_hash FROM users")) {
		t.Error("the password changed")
	}
}

func TestChangePassword(t *testing.T) {
	h, user, c := setup(t)
	other := h.LoginAs(user)
	bystander := h.LoginAs(h.CreateUser("bystander@example.com", roles.Member))
	h.Exec("INSERT INTO password_resets (token_hash, user_id, expires_at) VALUES ('h', ?, ?)", user.ID, future)

	const password = "NewMemberPass123456"
	resp := c.Post("/profile/password", url.Values{
		"current_password": {testutil.Password}, "new_password": {" " + password}, "confirm_password": {password + " "},
	}).Want(t, http.StatusSeeOther)
	if loc := resp.Header.Get("Location"); loc != "/profile?password_changed=1" {
		t.Errorf("redirected to %q", loc)
	}
	if !security.VerifyPassword(t.Context(), password, h.Text("SELECT password_hash FROM users WHERE id = ?", user.ID)) {
		t.Error("the new password does not work")
	}
	contains(t, c.Get("/profile?password_changed=1").Want(t, http.StatusOK).Text, true, "Your password has been changed")
	other.Get("/profile").Want(t, http.StatusSeeOther)
	bystander.Get("/profile").Want(t, http.StatusOK)
	if h.Int("SELECT COUNT(*) FROM password_resets WHERE used_at IS NULL") != 0 {
		t.Error("an old reset link still works")
	}
	if h.Int("SELECT COUNT(*) FROM audit_log WHERE action = 'password_changed'") != 1 {
		t.Error("not audited")
	}
}

func TestSessionList(t *testing.T) {
	h, user, c := setup(t)
	h.Exec("INSERT INTO sessions (token_hash, user_id, expires_at) VALUES ('nulls', ?, ?)", user.ID, future)
	h.Exec("INSERT INTO sessions (token_hash, user_id, expires_at) VALUES ('expired', ?, '2020-01-01T00:00:00+00:00')", user.ID)
	h.Exec("INSERT INTO sessions (token_hash, user_id, expires_at, purpose) VALUES ('challenge', ?, ?, 'webauthn')", user.ID, future)

	page := c.Get("/profile").Want(t, http.StatusOK).Text
	contains(t, page, true, "Active sessions (2)", "this device", "unknown IP", "expires 1 Jan 2999")
	if n := strings.Count(page, `action="/profile/sessions/`); n != 3 { // one each, and "all other devices"
		t.Errorf("%d session forms", n)
	}
}

func TestRevokeSession(t *testing.T) {
	h, user, c := setup(t)
	victim := h.CreateUser("victim@example.com", roles.Admin)
	add := func(owner int64, hash, purpose string) string {
		id := h.Exec("INSERT INTO sessions (token_hash, user_id, expires_at, purpose) VALUES (?, ?, ?, ?)", hash, owner, future, purpose)
		return fmt.Sprintf("/profile/sessions/%d/revoke", id)
	}
	current := fmt.Sprintf("/profile/sessions/%d/revoke", h.Int("SELECT id FROM sessions WHERE user_id = ?", user.ID))
	own := add(user.ID, "own", "session")

	for _, path := range []string{add(victim.ID, "victim", "session"), add(user.ID, "challenge", "webauthn"),
		"/profile/sessions/99999/revoke", "/profile/sessions/abc/revoke"} {
		c.Post(path, nil).Want(t, http.StatusNotFound)
	}
	if loc := c.Post(own, nil).Want(t, http.StatusSeeOther).Header.Get("Location"); loc != "/profile?sessions_revoked=1" {
		t.Errorf("redirected to %q", loc)
	}
	if n := h.Int("SELECT COUNT(*) FROM sessions"); n != 3 {
		t.Errorf("%d sessions left, want 3", n)
	}
	c.Get("/profile").Want(t, http.StatusOK)

	if loc := c.Post(current, nil).Want(t, http.StatusSeeOther).Header.Get("Location"); loc != "/auth/login" {
		t.Errorf("redirected to %q", loc)
	}
	if c.Cookie(web.SessionCookie) != "" {
		t.Error("session cookie kept")
	}
	c.Get("/profile").Want(t, http.StatusSeeOther)
}

func TestRevokeOtherSessions(t *testing.T) {
	h, user, c := setup(t)
	others := []*testutil.Client{h.LoginAs(user), h.LoginAs(user)}
	bystander := h.LoginAs(h.CreateUser("bystander@example.com", roles.Member))
	h.Exec("INSERT INTO sessions (token_hash, user_id, expires_at, purpose) VALUES ('challenge', ?, ?, 'webauthn')", user.ID, future)

	loc := c.Post("/profile/sessions/revoke-others", nil).Want(t, http.StatusSeeOther).Header.Get("Location")
	if loc != "/profile?sessions_revoked=2" {
		t.Errorf("redirected to %q", loc)
	}
	contains(t, c.Get(loc).Want(t, http.StatusOK).Text, true, "Signed out 2 other session(s)")
	for _, other := range others {
		other.Get("/profile").Want(t, http.StatusSeeOther)
	}
	bystander.Get("/profile").Want(t, http.StatusOK)
}
