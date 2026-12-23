package web_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/OMG-Software/Atomiser/internal/config"
	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/testutil"
	"github.com/OMG-Software/Atomiser/internal/web"
)

func TestSafeNext(t *testing.T) {
	for in, want := range map[string]string{
		"": "/", "/videos/1": "/videos/1", "https://evil.test": "/", "//evil.test": "/", "/\\evil.test": "/",
		"javascript:alert(1)": "/", "videos": "/", "/a\r\nb": "/", "/a?b=1": "/a?b=1",
	} {
		if got := web.SafeNext(in); got != want {
			t.Errorf("SafeNext(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestClientIP(t *testing.T) {
	for _, tc := range []struct{ remote, real, forwarded, want string }{
		{"198.51.100.1:1234", "203.0.113.9", "203.0.113.9", "198.51.100.1"}, // direct clients cannot spoof
		{"127.0.0.1:1234", "203.0.113.9", "1.1.1.1", "203.0.113.9"},
		{"@", "203.0.113.9", "", "203.0.113.9"},
		{"@", "", "6.6.6.6, 203.0.113.9", "203.0.113.9"}, // only the proxy's own entry counts
		{"127.0.0.1:1234", "junk", "junk", "127.0.0.1"},
		{"@", "", "", ""},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = tc.remote
		if tc.real != "" {
			r.Header.Set("X-Real-IP", tc.real)
		}
		if tc.forwarded != "" {
			r.Header.Set("X-Forwarded-For", tc.forwarded)
		}
		if got := web.ClientIP(r); got != tc.want {
			t.Errorf("%+v: got %q", tc, got)
		}
	}
}

func TestSecurityHeadersAndCookies(t *testing.T) {
	h := testutil.New(t, func(c *config.Config) { c.Production = true })
	resp := h.Client().Get("/nowhere").Want(t, http.StatusNotFound)
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'self';") || strings.Contains(csp, "script-src 'self' 'unsafe-inline'") {
		t.Errorf("CSP = %q", csp)
	}
	for _, name := range []string{"X-Content-Type-Options", "X-Frame-Options", "Referrer-Policy", "Strict-Transport-Security"} {
		if resp.Header.Get(name) == "" {
			t.Errorf("missing %s", name)
		}
	}
	for _, c := range resp.Cookies() {
		if c.Name == web.CSRFCookie && (!c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode) {
			t.Errorf("csrf cookie = %+v", c)
		}
	}
}

func TestStaticFiles(t *testing.T) {
	c := testutil.New(t).Client()
	page := c.Get("/nowhere").Text
	start := strings.Index(page, "/static/css/atomiser.css?v=")
	if start < 0 {
		t.Fatalf("no versioned stylesheet in %s", page)
	}
	versioned, _, _ := strings.Cut(page[start:], `"`)
	if cc := c.Get(versioned).Want(t, 200).Header.Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Errorf("versioned Cache-Control = %q", cc)
	}
	if cc := c.Get("/static/css/atomiser.css?v=old").Want(t, 200).Header.Get("Cache-Control"); cc != "no-cache" {
		t.Errorf("stale Cache-Control = %q", cc)
	}
	for _, path := range []string{versioned, "/favicon.ico"} {
		if resp := testutil.New(t).Client().Get(path).Want(t, 200); len(resp.Cookies()) > 0 {
			t.Errorf("%s sets a cookie", path)
		}
	}
	c.Get("/static/css/").Want(t, 404)
	c.Get("/templates/base.html").Want(t, 404)
}

func TestDevice(t *testing.T) {
	for ua, want := range map[string]string{
		"": "Unknown device",
		"Mozilla/5.0 (Windows NT 10.0) Chrome/1 Safari/1 Edg/1": "Edge on Windows",
		"Mozilla/5.0 (iPhone; like Mac OS X) Safari/1":          "Safari on iPhone",
		"curl/8": "curl/8",
	} {
		if got := web.Device(ua); got != want {
			t.Errorf("Device(%q) = %q, want %q", ua, got, want)
		}
	}
}

func TestFormatting(t *testing.T) {
	for in, want := range map[string]string{"": "?", "Ada Lovelace": "AL", "ada@example.com": "AD", "a.b_c": "AC", "@x": "?"} {
		if got := web.Initials(in); got != want {
			t.Errorf("Initials(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[int64]string{0: "", 5: "0:05", 65: "1:05", 3661: "1:01:01"} {
		if got := web.Duration(in); got != want {
			t.Errorf("Duration(%d) = %q, want %q", in, got, want)
		}
	}
	if got := web.FileSize(1536); got != "1.5 KB" {
		t.Errorf("FileSize = %q", got)
	}
}

// An error page keeps the navigation of whoever is signed in, both when a
// handler fails and when no route matches.
func TestErrorPagesKnowTheUser(t *testing.T) {
	h := testutil.New(t)
	c := h.LoginAs(h.CreateUser("m@example.com", "member"))
	for _, path := range []string{"/videos/none", "/nowhere", "/admin/"} {
		if body := c.Get(path).Text; !strings.Contains(body, "/auth/logout") || strings.Contains(body, "/auth/login") {
			t.Errorf("%s does not show the signed-in navigation", path)
		}
	}
	if body := h.Client().Get("/nowhere").Text; !strings.Contains(body, "/auth/login") {
		t.Error("a visitor is not offered the login page")
	}
}

func TestExpiredSessionIsRefused(t *testing.T) {
	h := testutil.New(t)
	c := h.LoginAs(h.CreateUser("m@example.com", "member"))
	c.Get("/profile").Want(t, http.StatusOK)
	h.Exec("UPDATE sessions SET expires_at = ?", db.Stamp(time.Now().Add(-time.Minute)))
	c.Get("/profile").Want(t, http.StatusSeeOther)
	if h.Int("SELECT COUNT(*) FROM sessions") != 0 {
		t.Error("the expired session was kept")
	}
}

func TestSessionCookieFlags(t *testing.T) {
	for _, production := range []bool{false, true} {
		h := testutil.New(t, func(c *config.Config) { c.Production = production })
		user := h.CreateUser("m@example.com", "member")
		// Not with h.Client(), whose cookie jar hides the flags.
		req, _ := http.NewRequest("POST", h.URL+"/auth/login", strings.NewReader(url.Values{
			"csrf": {"x"}, "email": {user.Email}, "password": {testutil.Password}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(&http.Cookie{Name: web.CSRFCookie, Value: "x"})
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		found := false
		for _, cookie := range resp.Cookies() {
			if cookie.Name == web.SessionCookie {
				found = true
				if !cookie.HttpOnly || cookie.Secure != production || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" {
					t.Errorf("production %v: %+v", production, cookie)
				}
			}
		}
		if !found {
			t.Errorf("production %v: status %d without a session cookie", production, resp.StatusCode)
		}
	}
}

// Query strings hold reset, invite and unsubscribe tokens, and an internal error
// can name tables, paths or addresses.
func TestNothingSecretIsLoggedOrShown(t *testing.T) {
	h := testutil.New(t)
	c := h.LoginAs(h.CreateUser("m@example.com", "member"))
	c.Get("/auth/reset?token=hush-hush")
	h.Exec("ALTER TABLE videos RENAME TO gone")
	page := c.Get("/").Want(t, http.StatusInternalServerError).Text
	if strings.Contains(page, "no such table") || !strings.Contains(page, "Something went wrong") {
		t.Error("the error page shows the internal error")
	}
	if logs := h.Log.String(); strings.Contains(logs, "hush-hush") || !strings.Contains(logs, "no such table") {
		t.Errorf("log:\n%s", logs)
	}
}
