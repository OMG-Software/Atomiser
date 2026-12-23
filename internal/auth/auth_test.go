package auth_test

import (
	"encoding/binary"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	vwa "github.com/descope/virtualwebauthn"
	"github.com/pquerna/otp/totp"

	"github.com/OMG-Software/Atomiser/internal/config"
	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/roles"
	"github.com/OMG-Software/Atomiser/internal/security"
	"github.com/OMG-Software/Atomiser/internal/testutil"
	"github.com/OMG-Software/Atomiser/internal/web"
)

const (
	member      = "member@example.com"
	newPassword = "BrandNewPass12345"
)

func lowThreshold(c *config.Config) { c.LoginMaxFailuresPerEmail, c.LoginMaxFailuresPerIP = 3, 100 }

func withMail(c *config.Config) { testutil.WithMail("smtp.invalid", 25)(c) }

func login(c *testutil.Client, email, password string, extra ...string) *testutil.Response {
	form := url.Values{"email": {email}, "password": {password}, "next": {"/"}}
	for i := 0; i < len(extra); i += 2 {
		form.Set(extra[i], extra[i+1])
	}
	return c.Post("/auth/login", form)
}

func signedIn(t *testing.T, c *testutil.Client) bool {
	t.Helper()
	return c.Get("/auth/passkeys").StatusCode == http.StatusOK
}

func contains(t *testing.T, r *testutil.Response, want string) {
	t.Helper()
	if !strings.Contains(r.Text, want) {
		t.Fatalf("%q not found in:\n%s", want, r.Text)
	}
}

func TestLogin(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	h.CreateUser(member, roles.Member)
	h.Exec("INSERT INTO users (email, password_hash, role) VALUES ('corrupt@example.com', 'not-a-hash', 'member')")

	for _, tc := range []struct {
		name, email, password string
		status                int
	}{
		{"ok", member, testutil.Password, 303},
		{"mixed case and spaces", " Member@Example.com ", testutil.Password, 303},
		{"pasted trailing space", member, testutil.Password + " ", 303},
		{"wrong password", member, "wrongpassword", 401},
		{"unknown email", "nobody@example.com", "whatever12345", 401},
		{"corrupt stored hash", "corrupt@example.com", "whatever12345", 401},
		{"missing fields", "", "", 400},
	} {
		c := h.Client()
		login(c, tc.email, tc.password).Want(t, tc.status)
		if got := signedIn(t, c); got != (tc.status == 303) {
			t.Errorf("%s: signed in = %v", tc.name, got)
		}
	}
	if n := h.Int("SELECT COUNT(*) FROM audit_log WHERE action = 'login'"); n != 3 {
		t.Errorf("%d logins audited", n)
	}
	if n := h.Int("SELECT COUNT(*) FROM audit_log WHERE action = 'login_failed'"); n != 3 {
		t.Errorf("%d failures audited", n)
	}
}

// Hashes made from untrimmed input by earlier versions must keep working.
func TestLoginTriesThePasswordAsTyped(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	hash, err := security.HashPassword(t.Context(), " spaced password 1 ")
	if err != nil {
		t.Fatal(err)
	}
	h.Exec("INSERT INTO users (email, password_hash, role) VALUES (?, ?, 'member')", member, hash)
	login(h.Client(), member, " spaced password 1 ").Want(t, 303)
	login(h.Client(), member, "spaced password 1").Want(t, 401)
}

// Unknown addresses used to skip Argon2 entirely, which showed in the timing.
// Not parallel, so that it measures only itself.
func TestUnknownEmailCostsAPasswordCheck(t *testing.T) {
	h := testutil.New(t)
	security.BurnPasswordCheck(t.Context(), "warm up")
	start := time.Now()
	security.BurnPasswordCheck(t.Context(), "x")
	oneCheck := time.Since(start)

	c := h.Client()
	c.CSRF()
	start = time.Now()
	login(c, "nobody@example.com", "whatever12345").Want(t, 401)
	if took := time.Since(start); took < oneCheck/3 {
		t.Errorf("answered in %v, a password check takes %v", took, oneCheck)
	}
}

func TestCSRFComesFirst(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	c := h.LoginAs(h.CreateUser(member, roles.Member))
	for _, path := range []string{"/auth/login", "/auth/register", "/auth/forgot", "/auth/reset",
		"/auth/totp/setup", "/auth/passkeys/1/delete"} {
		c.Post(path, url.Values{"csrf": {""}}).Want(t, 403)
		c.Post(path, url.Values{"csrf": {"wrong"}, "email": {member}, "password": {testutil.Password}}).Want(t, 403)
	}
}

func TestLoginRedirect(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	h.CreateUser(member, roles.Member)
	for next, want := range map[string]string{
		"/videos/upload": "/videos/upload", "https://evil.test": "/", "//evil.test": "/", "javascript:alert(1)": "/",
	} {
		if got := login(h.Client(), member, testutil.Password, "next", next).Want(t, 303).Header.Get("Location"); got != want {
			t.Errorf("next=%q went to %q", next, got)
		}
		page := h.Client().Get("/auth/login?next="+url.QueryEscape(next)).Want(t, 200)
		contains(t, page, `name="next" value="`+want+`"`)
	}
	contains(t, h.Client().Get("/auth/login?reset=1").Want(t, 200), "Your password has been changed")
}

func TestLogout(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	h.CreateUser(member, roles.Member)
	c := h.Client()
	login(c, member, testutil.Password).Want(t, 303)
	token := c.Cookie(web.SessionCookie)
	c.Get("/auth/logout").Want(t, 303)
	c.SetCookie(web.SessionCookie, token)
	if signedIn(t, c) {
		t.Error("the old session still works after signing out")
	}
}

func TestLockout(t *testing.T) {
	t.Parallel()
	h := testutil.New(t, lowThreshold)
	h.CreateUser(member, roles.Member)
	var answers []string
	// Mixed case matters: failures were once recorded and counted differently.
	for _, email := range []string{"  Member@Example.COM ", "  Ghost@Example.COM "} {
		c := h.Client()
		for range 3 {
			login(c, email, "WrongPassword123").Want(t, 401)
		}
		// The right password must not walk through a lockout.
		r := login(c, email, testutil.Password).Want(t, 429)
		contains(t, r, "Too many attempts")
		answers = append(answers, strings.ReplaceAll(r.Text, c.CSRF(), ""))
	}
	if answers[0] != answers[1] {
		t.Error("the throttle answer differs between known and unknown addresses")
	}
	if h.Text("SELECT locked_until FROM users WHERE email = ?", member) == "" {
		t.Error("account not marked as locked")
	}
}

func TestSuccessClearsFailures(t *testing.T) {
	t.Parallel()
	h := testutil.New(t, lowThreshold)
	h.CreateUser(member, roles.Member)
	c := h.Client()
	for range 2 {
		login(c, "MEMBER@example.com", "WrongPassword123").Want(t, 401)
	}
	login(c, member, testutil.Password).Want(t, 303)
	if n := h.Int("SELECT COUNT(*) FROM login_attempts WHERE key_kind = 'email'"); n != 0 {
		t.Errorf("%d attempts left", n)
	}
	// Failures keep counting against the source address; the success does not.
	if n := h.Int("SELECT COUNT(*) FROM login_attempts WHERE key_kind = 'ip'"); n != 2 {
		t.Errorf("%d attempts counted for the address, want 2", n)
	}
}

func invite(h *testutil.Harness, maxUses int, expires time.Duration) string {
	token := security.NewToken()
	h.Exec("INSERT INTO invites (token_hash, max_uses, expires_at) VALUES (?, ?, ?)",
		security.HashToken(token), maxUses, db.Stamp(time.Now().Add(expires)))
	return token
}

func registration(token, email string) url.Values {
	return url.Values{"token": {token}, "email": {email}, "password": {newPassword}, "display_name": {"New Member"}}
}

func TestRegister(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	token := invite(h, 1, time.Hour)
	c := h.Client()
	contains(t, c.Get("/auth/register?token="+token).Want(t, 200), token)
	c.Post("/auth/register", registration(" "+token+" ", " New@Example.com ")).Want(t, 303)
	if !signedIn(t, c) {
		t.Error("not signed in after registering")
	}
	if n := h.Int(`SELECT COUNT(*) FROM users u JOIN invites i ON i.used_by = u.id
		WHERE u.email = 'new@example.com' AND u.role = 'member' AND i.used_count = 1`); n != 1 {
		t.Error("user or invite not stored as expected")
	}
	login(h.Client(), "new@example.com", newPassword).Want(t, 303)
	contains(t, h.Client().Post("/auth/register", registration(token, "b@example.com")).Want(t, 400), "already used")
}

func TestRegisterRefusals(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	h.CreateUser(member, roles.Member)
	token := invite(h, 1, time.Hour)
	revoked := invite(h, 1, time.Hour)
	h.Exec("UPDATE invites SET revoked_at = ? WHERE token_hash = ?", db.Now(), security.HashToken(revoked))

	for name, tc := range map[string]struct{ field, value, message string }{
		"unknown invite":   {"token", "nonsense", "invalid, already used, or expired"},
		"missing invite":   {"token", "", "invalid, already used, or expired"},
		"expired invite":   {"token", invite(h, 1, -time.Hour), "invalid, already used, or expired"},
		"revoked invite":   {"token", revoked, "invalid, already used, or expired"},
		"duplicate email":  {"email", "MEMBER@example.com", "already exists"},
		"not an email":     {"email", "nonsense", "valid email"},
		"named address":    {"email", "x <x@example.com>", "valid email"},
		"header injection": {"email", "x@example.com\r\nBcc: y@example.com", "valid email"},
		"long email":       {"email", strings.Repeat("a", 250) + "@example.com", "valid email"},
		"blank name":       {"display_name", "  ", "Display name"},
		"long name":        {"display_name", strings.Repeat("é", 81), "Display name"},
		"weak password":    {"password", "short", "12 characters"},
		"long password":    {"password", strings.Repeat("a1", 65), "128 characters"},
	} {
		form := registration(token, "new@example.com")
		form.Set(tc.field, tc.value)
		r := h.Client().Post("/auth/register", form)
		if r.StatusCode != 400 || !strings.Contains(r.Text, tc.message) {
			t.Errorf("%s: status %d\n%s", name, r.StatusCode, r.Text)
		}
	}
	if h.Int("SELECT COUNT(*) FROM users") != 1 || h.Int("SELECT SUM(used_count) FROM invites") != 0 {
		t.Error("a refused registration left something behind")
	}
}

func TestRegisterThrottlesInviteGuessing(t *testing.T) {
	t.Parallel()
	h := testutil.New(t, func(c *config.Config) { c.LoginMaxFailuresPerIP = 2 })
	c := h.Client()
	for range 2 {
		c.Post("/auth/register", registration("guess", "new@example.com")).Want(t, 400)
	}
	c.Post("/auth/register", registration(invite(h, 1, time.Hour), "new@example.com")).Want(t, 429)
}

// inParallel posts the forms at the same time and counts the responses by status.
func inParallel(h *testutil.Harness, path string, forms []url.Values) map[int]int {
	var mu sync.Mutex
	var wg sync.WaitGroup
	statuses := map[int]int{}
	for _, form := range forms {
		c := h.Client()
		c.CSRF()
		wg.Go(func() {
			r := c.Post(path, form)
			mu.Lock()
			defer mu.Unlock()
			statuses[r.StatusCode]++
		})
	}
	wg.Wait()
	return statuses
}

func TestConcurrentRegistration(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	shared := invite(h, 3, time.Hour)
	var forms []url.Values
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		forms = append(forms, registration(shared, name+"@example.com"))
	}
	if got := inParallel(h, "/auth/register", forms); got[303] != 3 || got[400] != 2 {
		t.Errorf("sharing an invite: %v", got)
	}

	same := invite(h, 5, time.Hour)
	forms = nil
	for range 4 {
		forms = append(forms, registration(same, "same@example.com"))
	}
	if got := inParallel(h, "/auth/register", forms); got[303] != 1 || got[400] != 3 {
		t.Errorf("same address: %v", got)
	}
	if n := h.Int("SELECT used_count FROM invites WHERE token_hash = ?", security.HashToken(same)); n != 1 {
		t.Errorf("invite used %d times for one account", n)
	}
}

var resetLink = regexp.MustCompile(`https?://\S+/auth/reset\?token=(\S+)`)

func requestReset(t *testing.T, h *testutil.Harness, email string) (token string) {
	t.Helper()
	h.Client().Post("/auth/forgot", url.Values{"email": {email}}).Want(t, 200)
	m := resetLink.FindStringSubmatch(h.Text("SELECT body FROM email_queue WHERE kind = 'password_reset' ORDER BY id DESC LIMIT 1"))
	if m == nil {
		t.Fatal("no reset link queued")
	}
	return m[1]
}

func resetForm(token, password string) url.Values {
	return url.Values{"token": {token}, "password": {password}, "confirm_password": {password}}
}

func TestForgotWithoutMail(t *testing.T) {
	t.Parallel()
	for name, configure := range map[string]func(*config.Config){
		"mail off": func(*config.Config) {},
		// The Host header must never stand in for SITE_URL.
		"no site url": func(c *config.Config) { withMail(c); c.SiteURL = "" },
	} {
		h := testutil.New(t, configure)
		h.CreateUser(member, roles.Member)
		contains(t, h.Client().Get("/auth/forgot").Want(t, 200), "Contact an admin")
		r := h.Client().Post("/auth/forgot", url.Values{"email": {member}}).Want(t, 400)
		if n := strings.Count(r.Text, "not available"); n != 1 {
			t.Errorf("%s: error shown %d times", name, n)
		}
		if h.Int("SELECT COUNT(*) FROM password_resets") != 0 {
			t.Errorf("%s: a token was made", name)
		}
	}
}

func TestForgotDoesNotRevealAccounts(t *testing.T) {
	t.Parallel()
	h := testutil.New(t, withMail, lowThreshold)
	h.CreateUser(member, roles.Member)
	ask := func(email string, status int) string {
		c := h.Client()
		r := c.Post("/auth/forgot", url.Values{"email": {email}}).Want(t, status)
		return strings.ReplaceAll(r.Text, c.CSRF(), "")
	}
	for range 3 {
		if ask(member, 200) != ask("nobody@example.com", 200) {
			t.Fatal("answers differ")
		}
	}
	if ask(" MEMBER@example.com", 429) != ask(" NOBODY@example.com", 429) {
		t.Fatal("throttle answers differ")
	}
	if n := h.Int("SELECT COUNT(*) FROM email_queue WHERE to_address = ? AND status = 'queued'", member); n != 3 {
		t.Errorf("%d messages queued, want 3", n)
	}
	if n := h.Int("SELECT COUNT(*) FROM email_queue"); n != 3 {
		t.Errorf("%d messages in total, want 3", n)
	}
}

// Each commit waits for the disk, so one more for real accounts would give them
// away in the response time.
func TestCommitsDoNotRevealAccounts(t *testing.T) {
	t.Parallel()
	h := testutil.New(t, withMail)
	newDevice(vwa.AuthenticatorOptions{}).register(t, h.LoginAs(h.CreateUser(member, roles.Member))).Want(t, 200)
	c := h.Client()
	c.Get("/auth/login")
	for name, request := range map[string]func(email string){
		"forgot": func(email string) { c.Post("/auth/forgot", url.Values{"email": {email}}).Want(t, 200) },
		"passkey": func(email string) {
			c.PostJSON("/auth/passkey/login/options", map[string]any{"csrf": c.CSRF(), "email": email}).Want(t, 200)
		},
	} {
		commits := func(email string) int {
			before := walCommits(t, h.Cfg.DatabasePath)
			request(email)
			return walCommits(t, h.Cfg.DatabasePath) - before
		}
		if known, unknown := commits(member), commits("nobody@example.com"); known != 1 || unknown != 1 {
			t.Errorf("%s: %d commits for an account, %d for an unknown address, want 1 each", name, known, unknown)
		}
	}
}

// walCommits counts the commits in the write-ahead log. The last frame of each
// has the size of the database in its header; in other frames that is zero.
func walCommits(t *testing.T, path string) (n int) {
	t.Helper()
	wal, err := os.ReadFile(path + "-wal")
	if err != nil || len(wal) < 32 {
		t.Fatalf("reading the WAL: %d bytes, %v", len(wal), err)
	}
	frame := 24 + int(binary.BigEndian.Uint32(wal[8:]))
	for at := 32; at+frame <= len(wal); at += frame {
		if binary.BigEndian.Uint32(wal[at+4:]) != 0 {
			n++
		}
	}
	return n
}

func TestReset(t *testing.T) {
	t.Parallel()
	h := testutil.New(t, withMail)
	other := h.LoginAs(h.CreateUser(member, roles.Member))

	old := requestReset(t, h, member)
	token := requestReset(t, h, member)
	h.Client().Get("/auth/reset?token="+old).Want(t, 400) // replaced by the newer one
	h.Exec("UPDATE password_resets SET used_at = NULL WHERE token_hash = ?", security.HashToken(old))
	c := h.Client()
	c.Get("/auth/reset?token="+token).Want(t, 200)

	contains(t, c.Post("/auth/reset", resetForm(token, "short")).Want(t, 400), "12 characters")
	contains(t, c.Post("/auth/reset", resetForm(token, strings.Repeat("a1", 65))).Want(t, 400), "128 characters")
	mismatch := resetForm(token, newPassword)
	mismatch.Set("confirm_password", "DifferentPass12345")
	contains(t, c.Post("/auth/reset", mismatch).Want(t, 400), "do not match")

	r := c.Post("/auth/reset", resetForm(token, newPassword)).Want(t, 303)
	if loc := r.Header.Get("Location"); loc != "/auth/login?reset=1" {
		t.Errorf("Location = %q", loc)
	}
	contains(t, c.Post("/auth/reset", resetForm(token, newPassword)).Want(t, 400), "invalid")
	h.Client().Get("/auth/reset?token="+old).Want(t, 400) // a reset cancels every other link
	if signedIn(t, other) {
		t.Error("an existing session survived the reset")
	}
	login(h.Client(), member, testutil.Password).Want(t, 401)
	login(h.Client(), member, newPassword).Want(t, 303)
}

func TestResetUnlocksAccount(t *testing.T) {
	t.Parallel()
	h := testutil.New(t, withMail, lowThreshold)
	h.CreateUser(member, roles.Member)
	token := requestReset(t, h, member)
	c := h.Client()
	for range 3 {
		login(c, member, "WrongPassword123").Want(t, 401)
	}
	login(c, member, testutil.Password).Want(t, 429)
	c.Post("/auth/reset", resetForm(token, newPassword)).Want(t, 303)
	login(c, member, newPassword).Want(t, 303)
}

func TestResetTokenLimits(t *testing.T) {
	t.Parallel()
	h := testutil.New(t, withMail)
	h.CreateUser(member, roles.Member)

	token := requestReset(t, h, member)
	forms := []url.Values{resetForm(token, newPassword+"a"), resetForm(token, newPassword+"b"), resetForm(token, newPassword+"c")}
	if got := inParallel(h, "/auth/reset", forms); got[303] != 1 || got[400] != 2 {
		t.Errorf("one token used in parallel: %v", got)
	}

	token = requestReset(t, h, member)
	h.Exec("UPDATE password_resets SET expires_at = ?", db.Stamp(time.Now().Add(-time.Minute)))
	h.Client().Get("/auth/reset?token="+token).Want(t, 400)
	h.Client().Post("/auth/reset", resetForm(token, newPassword)).Want(t, 400)
	h.Client().Get("/auth/reset").Want(t, 400)
}

func TestResetLinkIgnoresHostHeader(t *testing.T) {
	t.Parallel()
	h := testutil.New(t, withMail)
	h.CreateUser(member, roles.Member)
	form := url.Values{"email": {member}, "csrf": {"token"}}
	req, err := http.NewRequest("POST", h.URL+"/auth/forgot", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "evil.test"
	req.Header.Set("X-Forwarded-Host", "evil.test")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: web.CSRFCookie, Value: "token"})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	body := h.Text("SELECT body FROM email_queue")
	if !strings.Contains(body, "https://videos.example.com/auth/reset?token=") || strings.Contains(body, "evil.test") {
		t.Errorf("status %d, body:\n%s", resp.StatusCode, body)
	}
}

var manualSecret = regexp.MustCompile(`Manual secret: <code>([A-Z2-7]{32})</code>`)

func code(t *testing.T, secret string, at time.Time) string {
	t.Helper()
	c, err := totp.GenerateCode(secret, at)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestTOTPSetup(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	c := h.LoginAs(h.CreateUser(member, roles.Member))
	if loc := h.Client().Get("/auth/totp/setup").Want(t, 303).Header.Get("Location"); !strings.HasPrefix(loc, "/auth/login") {
		t.Errorf("anonymous visitor sent to %q", loc)
	}

	page := c.Get("/auth/totp/setup").Want(t, 200)
	if page.Header.Get("Cache-Control") != "no-store" {
		t.Error("the page with the secret may be cached")
	}
	m := manualSecret.FindStringSubmatch(page.Text)
	if m == nil {
		t.Fatal("no secret on the page")
	}
	secret := m[1]
	contains(t, c.Get("/auth/totp/setup"), secret) // stable across visits

	// The error page used to lose the QR code.
	bad := c.Post("/auth/totp/setup", url.Values{"code": {"12345"}}).Want(t, 400)
	contains(t, bad, "Invalid code")
	contains(t, bad, `src="data:image/png;base64,`)
	contains(t, bad, secret)

	c.Post("/auth/totp/setup", url.Values{"code": {" " + code(t, secret, time.Now()) + " "}}).Want(t, 303)
	page = c.Get("/auth/totp/setup?success=1").Want(t, 200)
	contains(t, page, "is enabled on this account")
	if strings.Contains(page.Text, secret) || strings.Contains(page.Text, "data:image") {
		t.Error("the secret is still shown once enabled")
	}
	c.Post("/auth/totp/setup", url.Values{"code": {"000000"}}).Want(t, 303)
	if h.Text("SELECT totp_secret FROM users") != secret || h.Int("SELECT totp_enabled FROM users") != 1 {
		t.Error("stored TOTP state changed")
	}
}

func TestTOTPLogin(t *testing.T) {
	t.Parallel()
	h := testutil.New(t, func(c *config.Config) { c.LoginMaxFailuresPerEmail = 10 })
	const secret = "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP" // as written by pyotp.random_base32()
	h.CreateUser(member, roles.Member)
	h.Exec("UPDATE users SET totp_secret = ?, totp_enabled = 1", secret)
	c := h.Client()

	contains(t, login(c, member, testutil.Password).Want(t, 401), "Invalid two-factor code")
	login(c, member, testutil.Password, "totp_code", "12345").Want(t, 401)
	login(c, member, testutil.Password, "totp_code", code(t, secret, time.Now().Add(-5*time.Minute))).Want(t, 401)
	now := code(t, secret, time.Now())
	login(c, member, "WrongPassword123", "totp_code", now).Want(t, 401) // does not use the code up
	login(c, member, testutil.Password, "totp_code", now).Want(t, 303)
	login(c, member, testutil.Password, "totp_code", now).Want(t, 401) // replay
	login(c, member, testutil.Password, "totp_code", code(t, secret, time.Now().Add(30*time.Second))).Want(t, 303)
}

func TestTOTPGuessingLocksTheAccount(t *testing.T) {
	t.Parallel()
	h := testutil.New(t, lowThreshold)
	h.CreateUser(member, roles.Member)
	// Enabled without a secret must not be satisfiable at all.
	h.Exec("UPDATE users SET totp_enabled = 1")
	c := h.Client()
	for range 3 {
		login(c, member, testutil.Password, "totp_code", "000000").Want(t, 401)
	}
	login(c, member, testutil.Password, "totp_code", "000000").Want(t, 429)
}
