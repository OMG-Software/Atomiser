package auth_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	vwa "github.com/descope/virtualwebauthn"

	"github.com/OMG-Software/Atomiser/internal/config"
	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/roles"
	"github.com/OMG-Software/Atomiser/internal/security"
	"github.com/OMG-Software/Atomiser/internal/testutil"
	"github.com/OMG-Software/Atomiser/internal/web"
)

var localhost = vwa.RelyingParty{ID: "localhost", Name: "Atomiser", Origin: "http://localhost:8000"}

// device is an authenticator holding one passkey, used through a browser client.
type device struct {
	rp   vwa.RelyingParty
	auth vwa.Authenticator
	cred vwa.Credential
}

func newDevice(options vwa.AuthenticatorOptions) *device {
	return &device{localhost, vwa.NewAuthenticatorWithOptions(options), vwa.NewCredential(vwa.KeyTypeEC2)}
}

// with adds members to a JSON object.
func with(t *testing.T, object string, extra map[string]any) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(object), &out); err != nil {
		t.Fatal(err)
	}
	maps.Copy(out, extra)
	return out
}

// attest asks for registration options and returns the signed answer.
func (d *device) attest(t *testing.T, c *testutil.Client) map[string]any {
	t.Helper()
	r := c.PostJSON("/auth/passkey/register/options", map[string]any{"csrf": c.CSRF()}).Want(t, 200)
	options, err := vwa.ParseAttestationOptions(r.Text)
	if err != nil {
		t.Fatal(err)
	}
	d.auth.Options.UserHandle = []byte(options.UserID)
	return with(t, vwa.CreateAttestationResponse(d.rp, d.auth, d.cred, *options), map[string]any{"csrf": c.CSRF()})
}

func (d *device) register(t *testing.T, c *testutil.Client) *testutil.Response {
	t.Helper()
	return c.PostJSON("/auth/passkey/register", d.attest(t, c))
}

type loginOptions struct {
	Options struct {
		PublicKey struct {
			AllowCredentials []struct{ Type, ID string }
			UserVerification string
		}
	}
	TempToken string `json:"temp_token"`
}

func askLogin(t *testing.T, c *testutil.Client, email string) (*testutil.Response, loginOptions) {
	t.Helper()
	r := c.PostJSON("/auth/passkey/login/options", map[string]any{"csrf": c.CSRF(), "email": email}).Want(t, 200)
	var out loginOptions
	r.JSON(t, &out)
	return r, out
}

// assert asks for login options for email and returns the signed answer.
func (d *device) assert(t *testing.T, c *testutil.Client, email string) map[string]any {
	t.Helper()
	r, asked := askLogin(t, c, email)
	var raw struct{ Options json.RawMessage }
	r.JSON(t, &raw)
	options, err := vwa.ParseAssertionOptions(string(raw.Options))
	if err != nil {
		t.Fatal(err)
	}
	return with(t, vwa.CreateAssertionResponse(d.rp, d.auth, d.cred, *options),
		map[string]any{"csrf": c.CSRF(), "temp_token": asked.TempToken})
}

func (d *device) login(t *testing.T, c *testutil.Client, email string) *testutil.Response {
	t.Helper()
	return c.PostJSON("/auth/passkey/login", d.assert(t, c, email))
}

func jsonError(t *testing.T, r *testutil.Response, status int) string {
	t.Helper()
	var body struct {
		Success *bool
		Error   string
	}
	r.Want(t, status).JSON(t, &body)
	if body.Success == nil || *body.Success || body.Error == "" {
		t.Fatalf("not an error body: %s", r.Text)
	}
	return body.Error
}

func TestPasskeyRoundTrip(t *testing.T) {
	t.Parallel()
	for name, options := range map[string]vwa.AuthenticatorOptions{
		"hardware key": {Transports: []vwa.Transport{vwa.TransportUSB, vwa.TransportNFC}},
		// Apple and Google passkeys set both backup flags.
		"synced": {BackupEligible: true, BackupState: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := testutil.New(t)
			u := h.CreateUser(member, roles.Member)
			owner := h.LoginAs(u)
			contains(t, owner.Get("/auth/passkeys").Want(t, 200), "No passkeys registered yet")

			d := newDevice(options)
			d.register(t, owner).Want(t, 200)
			if got := string(d.auth.Options.UserHandle); got != fmt.Sprint(u.ID) {
				t.Errorf("user handle = %q", got)
			}
			page := owner.Get("/auth/passkeys").Want(t, 200)
			contains(t, page, "Registered credential #1")
			if name == "hardware key" {
				contains(t, page, "usb,nfc")
			}

			// A passkey is two factors already, so TOTP is not asked for.
			h.Exec("UPDATE users SET totp_enabled = 1, totp_secret = 'JBSWY3DPEHPK3PXP'")
			for range 2 { // a counter that stays at zero is not a clone
				c := h.Client()
				d.login(t, c, " MEMBER@example.com").Want(t, 200)
				if !signedIn(t, c) {
					t.Fatal("not signed in")
				}
			}
			if n := h.Int("SELECT COUNT(*) FROM login_attempts"); n != 0 {
				t.Errorf("%d attempts still counted after success", n)
			}

			owner.Post("/auth/passkeys/1/delete", nil).Want(t, 303)
			contains(t, owner.Get("/auth/passkeys"), "No passkeys registered yet")
			jsonError(t, d.login(t, h.Client(), member), 400)
			for _, action := range []string{"passkey_registered", "login_passkey", "passkey_removed"} {
				if h.Int("SELECT COUNT(*) FROM audit_log WHERE action = ? AND user_id = ?", action, u.ID) == 0 {
					t.Errorf("%s not audited", action)
				}
			}
		})
	}
}

// The challenge row lives in the sessions table and its token goes to anyone who
// names an address, so it was once possible to sign in as that person with it.
func TestChallengeTokenIsNotASession(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	u := h.CreateUser("boss@example.com", roles.Configurator)
	newDevice(vwa.AuthenticatorOptions{}).register(t, h.LoginAs(u)).Want(t, 200)

	_, asked := askLogin(t, h.Client(), u.Email)
	if n := h.Int("SELECT COUNT(*) FROM sessions WHERE purpose = 'webauthn' AND token_hash = ?",
		security.HashToken(asked.TempToken)); n != 1 {
		t.Fatal("no challenge stored, so this test proves nothing")
	}
	thief := h.Client()
	thief.SetCookie(web.SessionCookie, asked.TempToken)
	for _, path := range []string{"/", "/profile", "/admin/", "/upload", "/auth/passkeys", "/auth/totp/setup"} {
		r := thief.Get(path)
		if r.StatusCode != 303 || !strings.HasPrefix(r.Header.Get("Location"), "/auth/login") {
			t.Errorf("GET %s: status %d, Location %q", path, r.StatusCode, r.Header.Get("Location"))
		}
	}
	thief.PostJSON("/auth/passkey/register/options", map[string]any{"csrf": thief.CSRF()}).Want(t, 303)
	thief.Post("/auth/passkeys/1/delete", nil).Want(t, 303)
	if h.Int("SELECT COUNT(*) FROM webauthn_credentials") != 1 {
		t.Error("a challenge token removed a passkey")
	}
}

func TestSessionTokenIsNotAChallenge(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	owner := h.LoginAs(h.CreateUser(member, roles.Member))
	d := newDevice(vwa.AuthenticatorOptions{})
	d.register(t, owner).Want(t, 200)

	c := h.Client()
	answer := d.assert(t, c, member)
	// Even with the pending state copied across, only the row's purpose decides.
	h.Exec(`UPDATE sessions SET webauthn_state = (SELECT webauthn_state FROM sessions WHERE purpose = 'webauthn')
		WHERE purpose = 'session'`)
	answer["temp_token"] = owner.Cookie(web.SessionCookie)
	jsonError(t, c.PostJSON("/auth/passkey/login", answer), 400)
	if !signedIn(t, owner) {
		t.Error("the session was consumed")
	}
}

func TestLoginOptionsDoNotRevealAccounts(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	h.CreateUser("nokeys@example.com", roles.Member)
	newDevice(vwa.AuthenticatorOptions{}).register(t, h.LoginAs(h.CreateUser(member, roles.Member))).Want(t, 200)

	shape := func(r *testutil.Response) string {
		var body map[string]map[string]map[string]any
		var top map[string]json.RawMessage
		r.JSON(t, &top)
		_ = json.Unmarshal([]byte(r.Text), &body) // temp_token is a string and is skipped
		return fmt.Sprint(slices.Sorted(maps.Keys(top)), slices.Sorted(maps.Keys(body["options"]["publicKey"])))
	}
	id := func(email string) (string, string) {
		r, asked := askLogin(t, h.Client(), email)
		allowed := asked.Options.PublicKey.AllowCredentials
		if len(allowed) != 1 || allowed[0].Type != "public-key" || asked.TempToken == "" ||
			asked.Options.PublicKey.UserVerification != "required" {
			t.Fatalf("%s: %s", email, r.Text)
		}
		return allowed[0].ID, shape(r)
	}
	_, want := id(member)
	seen := map[string]bool{}
	for _, email := range []string{"nokeys@example.com", "nobody@example.com"} {
		first, got := id(email)
		again, _ := id(strings.ToUpper(email))
		if first != again {
			t.Errorf("%s: the decoy changes between requests", email)
		}
		if got != want {
			t.Errorf("%s: shape %s, want %s", email, got, want)
		}
		seen[first] = true
	}
	if len(seen) != 2 {
		t.Error("decoys are shared between addresses")
	}
	if n := h.Int("SELECT COUNT(*) FROM sessions WHERE purpose = 'webauthn'"); n != 1 {
		t.Errorf("%d challenges stored, want only the real one", n)
	}

	// Answering has to be just as uninformative as asking.
	d := newDevice(vwa.AuthenticatorOptions{})
	real := jsonError(t, d.login(t, h.Client(), member), 400)
	for _, email := range []string{"nokeys@example.com", "nobody@example.com"} {
		if got := jsonError(t, d.login(t, h.Client(), email), 400); got != real {
			t.Errorf("%s: %q, but %q for a real account", email, got, real)
		}
	}
}

func TestPasskeyLoginThrottle(t *testing.T) {
	t.Parallel()
	h := testutil.New(t, lowThreshold)
	h.CreateUser(member, roles.Member)
	var messages []string
	for _, email := range []string{" Member@example.com", " Nobody@example.com"} {
		c := h.Client()
		for range 3 {
			askLogin(t, c, email)
		}
		messages = append(messages, jsonError(t,
			c.PostJSON("/auth/passkey/login/options", map[string]any{"csrf": c.CSRF(), "email": email}), 429))
	}
	if messages[0] != messages[1] {
		t.Errorf("answers differ: %q", messages)
	}
}

func TestPasskeyLoginRefusals(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T) (*testutil.Harness, *device) {
		h := testutil.New(t)
		d := newDevice(vwa.AuthenticatorOptions{})
		d.cred.Counter = 5
		d.register(t, h.LoginAs(h.CreateUser(member, roles.Member))).Want(t, 200)
		d.cred.Counter = 6
		return h, d
	}
	refused := func(t *testing.T, h *testutil.Harness, c *testutil.Client, answer map[string]any) {
		t.Helper()
		jsonError(t, c.PostJSON("/auth/passkey/login", answer), 400)
		if c.Cookie(web.SessionCookie) != "" {
			t.Error("a session was started")
		}
	}

	t.Run("replay", func(t *testing.T) {
		t.Parallel()
		h, d := setup(t)
		answer := d.assert(t, h.Client(), member)
		c := h.Client()
		answer["csrf"] = c.CSRF()
		c.PostJSON("/auth/passkey/login", answer).Want(t, 200)
		again := h.Client()
		answer["csrf"] = again.CSRF()
		refused(t, h, again, answer)
	})
	t.Run("failure uses the challenge up", func(t *testing.T) {
		t.Parallel()
		h, d := setup(t)
		c := h.Client()
		answer := d.assert(t, c, member)
		response := answer["response"].(map[string]any)
		signature := response["signature"]
		response["signature"] = "AAAA"
		refused(t, h, c, answer)
		response["signature"] = signature
		refused(t, h, c, answer)
	})
	t.Run("cloned key", func(t *testing.T) {
		t.Parallel()
		h, d := setup(t)
		d.login(t, h.Client(), member).Want(t, 200)
		if n := h.Int("SELECT sign_count FROM webauthn_credentials"); n != 6 {
			t.Errorf("sign_count = %d", n)
		}
		c := h.Client()
		refused(t, h, c, d.assert(t, c, member)) // counter did not advance
	})
	t.Run("expired", func(t *testing.T) {
		t.Parallel()
		h, d := setup(t)
		c := h.Client()
		answer := d.assert(t, c, member)
		h.Exec("UPDATE sessions SET expires_at = ? WHERE purpose = 'webauthn'", db.Stamp(time.Now().Add(-time.Second)))
		refused(t, h, c, answer)
	})
	t.Run("no user verification", func(t *testing.T) {
		t.Parallel()
		h, d := setup(t)
		d.auth.Options.UserNotVerified = true
		c := h.Client()
		refused(t, h, c, d.assert(t, c, member))
	})
	t.Run("wrong origin", func(t *testing.T) {
		t.Parallel()
		h, d := setup(t)
		d.rp.Origin = "https://evil.test"
		c := h.Client()
		refused(t, h, c, d.assert(t, c, member))
	})
	t.Run("another user's passkey", func(t *testing.T) {
		t.Parallel()
		h, _ := setup(t)
		mallory := newDevice(vwa.AuthenticatorOptions{})
		mallory.register(t, h.LoginAs(h.CreateUser("mallory@example.com", roles.Member))).Want(t, 200)
		c := h.Client()
		refused(t, h, c, mallory.assert(t, c, member))
	})
}

func TestPasskeyRegistrationRefusals(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	c := h.LoginAs(h.CreateUser(member, roles.Member))

	d := newDevice(vwa.AuthenticatorOptions{})
	answer := d.attest(t, c)
	c.PostJSON("/auth/passkey/register", answer).Want(t, 200)
	contains(t, c.PostJSON("/auth/passkey/register", answer).Want(t, 400), "No pending passkey registration")
	contains(t, d.register(t, c).Want(t, 400), "already registered")

	unverified := newDevice(vwa.AuthenticatorOptions{UserNotVerified: true})
	jsonError(t, unverified.register(t, c), 400)
	elsewhere := newDevice(vwa.AuthenticatorOptions{})
	elsewhere.rp.Origin = "https://evil.test"
	jsonError(t, elsewhere.register(t, c), 400)

	// State left by the Python version is refused, not an error.
	h.Exec(`UPDATE sessions SET webauthn_state = '{"challenge": "abc", "user_verification": "required"}'`)
	jsonError(t, c.PostJSON("/auth/passkey/register", answer), 400)
	if n := h.Int("SELECT COUNT(*) FROM webauthn_credentials"); n != 1 {
		t.Errorf("%d passkeys stored, want 1", n)
	}

	options := c.PostJSON("/auth/passkey/register/options", map[string]any{"csrf": c.CSRF()}).Want(t, 200)
	contains(t, options, `"excludeCredentials":[{`)
}

func TestPasskeyDeleteOwnOnly(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	newDevice(vwa.AuthenticatorOptions{}).register(t, h.LoginAs(h.CreateUser(member, roles.Member))).Want(t, 200)
	mallory := h.LoginAs(h.CreateUser("mallory@example.com", roles.Admin))
	mallory.Post("/auth/passkeys/1/delete", nil).Want(t, 404)
	mallory.Post("/auth/passkeys/nonsense/delete", nil).Want(t, 404)
	if h.Int("SELECT COUNT(*) FROM webauthn_credentials") != 1 {
		t.Error("someone else's passkey was removed")
	}
}

func TestJSONEndpointErrors(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	c := h.LoginAs(h.CreateUser(member, roles.Member))
	for _, path := range []string{"/auth/passkey/register/options", "/auth/passkey/register",
		"/auth/passkey/login/options", "/auth/passkey/login"} {
		post := func(body string) *testutil.Response {
			return c.Do("POST", path, "application/json", strings.NewReader(body))
		}
		for _, body := range []string{"", "{", "[]", `"x"`, `{"csrf": 1}`} {
			jsonError(t, post(body), http.StatusBadRequest)
		}
		jsonError(t, post(`{}`), http.StatusForbidden)
		jsonError(t, post(`{"csrf": "wrong", "id": "x"}`), http.StatusForbidden)
		jsonError(t, post(`{"csrf": "`+strings.Repeat("x", 2<<20)+`"}`), http.StatusRequestEntityTooLarge)
	}
	for _, body := range []map[string]any{{}, {"id": 5}, {"id": "x", "rawId": "!"}, {"response": nil}, {"email": 5}} {
		body["csrf"] = c.CSRF()
		for _, path := range []string{"/auth/passkey/register", "/auth/passkey/login/options", "/auth/passkey/login"} {
			jsonError(t, c.PostJSON(path, body), http.StatusBadRequest)
		}
	}
	h.Client().PostJSON("/auth/passkey/register/options", map[string]any{"csrf": "x"}).Want(t, 303)
}

func TestPasskeyOrigins(t *testing.T) {
	t.Parallel()
	h := testutil.New(t, func(c *config.Config) {
		c.WebAuthnRPID, c.SiteURL = "example.com", "https://videos.example.com:8443/path"
	})
	c := h.LoginAs(h.CreateUser(member, roles.Member))
	for origin, status := range map[string]int{
		"https://videos.example.com:8443": 200, "https://example.com": 200,
		"http://example.com": 400, "http://localhost:8000": 400, "https://other.example.com": 400,
	} {
		d := newDevice(vwa.AuthenticatorOptions{})
		d.rp = vwa.RelyingParty{ID: "example.com", Origin: origin}
		if got := d.register(t, c).StatusCode; got != status {
			t.Errorf("%s: status %d, want %d", origin, got, status)
		}
	}
}

func TestPasskeySettingsAreChecked(t *testing.T) {
	t.Parallel()
	for site, warn := range map[string]bool{
		"": true, "https://other.org": true, "https://Videos.Example.com": false, "https://example.com": false,
	} {
		h := testutil.New(t, func(c *config.Config) { c.WebAuthnRPID, c.SiteURL = "example.com", site })
		if got := strings.Contains(h.Log.String(), "level=WARN"); got != warn {
			t.Errorf("SITE_URL %q: warned = %v\n%s", site, got, h.Log)
		}
	}
}

// A bad WEBAUTHN_RP_ID, which the Python release tolerated, costs a site its
// passkeys but not its password logins.
func TestInvalidRelyingPartyIDDisablesPasskeys(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"", "https://example.com", "example.com:443", "127.0.0.1"} {
		h := testutil.New(t, func(c *config.Config) { c.WebAuthnRPID = id })
		if !strings.Contains(h.Log.String(), "WEBAUTHN_RP_ID") {
			t.Errorf("%q: nothing logged", id)
		}
		user := h.CreateUser(member, roles.Member)
		c := h.Client()
		jsonError(t, c.PostJSON("/auth/passkey/login/options", map[string]any{"csrf": c.CSRF(), "email": member}), http.StatusServiceUnavailable)
		c.Post("/auth/login", url.Values{"email": {member}, "password": {testutil.Password}}).Want(t, http.StatusSeeOther)
		h.LoginAs(user).Get("/auth/passkeys").Want(t, http.StatusOK)
	}
}

func TestDecoysSurviveRestartWithSecretKey(t *testing.T) {
	t.Parallel()
	decoy := func(secret string) string {
		h := testutil.New(t, func(c *config.Config) { c.SecretKey = secret })
		c := h.Client()
		var body struct {
			Options struct {
				PublicKey struct{ AllowCredentials []struct{ ID string } }
			}
		}
		c.PostJSON("/auth/passkey/login/options", map[string]any{"csrf": c.CSRF(), "email": "nobody@example.com"}).
			Want(t, http.StatusOK).JSON(t, &body)
		return body.Options.PublicKey.AllowCredentials[0].ID
	}
	// Each call starts the site anew.
	first, restarted, otherKey := decoy("a"), decoy("a"), decoy("b")
	if first != restarted {
		t.Error("decoy changed although SECRET_KEY did not")
	}
	if first == otherKey {
		t.Error("decoy does not depend on the key")
	}
	if noKey, noKeyRestarted := decoy(""), decoy(""); noKey == noKeyRestarted {
		t.Error("without a key the decoy can be computed by anyone")
	}
}
