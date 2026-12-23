// Package testutil runs the whole application against a temporary database.
package testutil

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/argon2"

	"github.com/OMG-Software/Atomiser/internal/config"
	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/security"
	"github.com/OMG-Software/Atomiser/internal/server"
	"github.com/OMG-Software/Atomiser/internal/web"
)

// Password is the password of every user made by CreateUser.
const Password = "TestPass123456"

// Harness is a running application.
type Harness struct {
	T   testing.TB
	Cfg *config.Config
	DB  *sql.DB
	App *server.App
	URL string
	Log *bytes.Buffer // application log output; read it only once requests are done
}

// New starts the application with a migrated temporary database. Workers are
// not started. Settings can be changed through configure.
func New(t testing.TB, configure ...func(*config.Config)) *Harness {
	t.Helper()
	cfg := Config(t, configure...)
	conn := OpenDB(t, cfg.DatabasePath)
	if err := db.Migrate(t.Context(), conn); err != nil {
		t.Fatal(err)
	}
	return Start(t, cfg, conn)
}

// Start runs the application on an already prepared database.
func Start(t testing.TB, cfg *config.Config, conn *sql.DB) *Harness {
	t.Helper()
	logs := &bytes.Buffer{}
	app, err := server.New(cfg, conn, slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(app.Handler)
	t.Cleanup(srv.Close)
	return &Harness{T: t, Cfg: cfg, DB: conn, App: app, URL: srv.URL, Log: logs}
}

// Config returns default settings rooted in a temporary directory.
func Config(t testing.TB, configure ...func(*config.Config)) *config.Config {
	t.Helper()
	dir := t.TempDir()
	vars := map[string]string{
		"DATABASE_PATH": filepath.Join(dir, "data", "atomiser.db"),
		"UPLOAD_DIR":    filepath.Join(dir, "uploads"),
	}
	cfg, err := config.FromLookup(func(k string) (string, bool) { v, ok := vars[k]; return v, ok })
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range configure {
		f(cfg)
	}
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// OpenDB opens a database that is closed with the test.
func OpenDB(t testing.TB, path string) *sql.DB {
	t.Helper()
	conn, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

// WithMail enables SMTP settings pointing at addr ("host:port").
func WithMail(host string, port int) func(*config.Config) {
	return func(c *config.Config) {
		c.SMTPHost, c.SMTPPort, c.SMTPStartTLS = host, port, false
		c.SMTPFrom, c.SiteURL = "noreply@example.com", "https://videos.example.com"
	}
}

// User is a stored test user.
type User struct {
	ID    int64
	Email string
	Role  string
}

// cheapHash is Password hashed with minimal cost so tests stay fast.
var cheapHash = func() string {
	salt := []byte("atomiser-test-salt")
	key := argon2.IDKey([]byte(Password), salt, 1, 64, 1, 32)
	enc := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=19$m=64,t=1,p=1$%s$%s", enc.EncodeToString(salt), enc.EncodeToString(key))
}()

// CreateUser stores a user whose password is Password.
func (h *Harness) CreateUser(email, role string) User {
	h.T.Helper()
	name, _, _ := strings.Cut(email, "@")
	id := h.Exec("INSERT INTO users (email, password_hash, display_name, role) VALUES (?, ?, ?, ?)",
		email, cheapHash, name, role)
	return User{ID: id, Email: email, Role: role}
}

// Exec runs a statement and returns the last insert id.
func (h *Harness) Exec(query string, args ...any) int64 {
	h.T.Helper()
	res, err := h.DB.Exec(query, args...)
	if err != nil {
		h.T.Fatalf("%s: %v", query, err)
	}
	id, _ := res.LastInsertId()
	return id
}

// Int runs a query returning one integer.
func (h *Harness) Int(query string, args ...any) int {
	h.T.Helper()
	var n int
	if err := h.DB.QueryRow(query, args...).Scan(&n); err != nil {
		h.T.Fatalf("%s: %v", query, err)
	}
	return n
}

// Text runs a query returning one string; NULL becomes "".
func (h *Harness) Text(query string, args ...any) string {
	h.T.Helper()
	var s sql.NullString
	if err := h.DB.QueryRow(query, args...).Scan(&s); err != nil {
		h.T.Fatalf("%s: %v", query, err)
	}
	return s.String
}

// Client is a browser-like client: it keeps cookies, supplies the CSRF token
// and does not follow redirects.
type Client struct {
	h    *Harness
	http *http.Client
	// Header is added to every request.
	Header http.Header
}

// Response is a fully read response.
type Response struct {
	*http.Response
	Text string
}

// Client returns a signed-out client.
func (h *Harness) Client() *Client {
	jar, _ := cookiejar.New(nil)
	return &Client{h: h, Header: http.Header{}, http: &http.Client{
		Jar:           jar,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// LoginAs returns a client with a live session for the user. The session is
// created directly in the database.
func (h *Harness) LoginAs(u User) *Client {
	h.T.Helper()
	c := h.Client()
	token := fmt.Sprintf("test-session-%d-%d", u.ID, h.Int("SELECT COUNT(*) FROM sessions"))
	h.Exec("INSERT INTO sessions (token_hash, user_id, expires_at) VALUES (?, ?, ?)",
		security.HashToken(token), u.ID, "2999-01-01T00:00:00.000000+00:00")
	c.SetCookie(web.SessionCookie, token)
	return c
}

// SetCookie stores a cookie in the client.
func (c *Client) SetCookie(name, value string) {
	u, _ := url.Parse(c.h.URL)
	c.http.Jar.SetCookies(u, []*http.Cookie{{Name: name, Value: value, Path: "/"}})
}

// Cookie returns a cookie value or "".
func (c *Client) Cookie(name string) string {
	u, _ := url.Parse(c.h.URL)
	for _, ck := range c.http.Jar.Cookies(u) {
		if ck.Name == name {
			return ck.Value
		}
	}
	return ""
}

// CSRF returns the client's token, fetching a page first if it has none.
func (c *Client) CSRF() string {
	if c.Cookie(web.CSRFCookie) == "" {
		c.Get("/healthz")
	}
	return c.Cookie(web.CSRFCookie)
}

// Get requests a path.
func (c *Client) Get(path string) *Response { return c.Do("GET", path, "", nil) }

// Post submits a form, adding the CSRF token unless form already has "csrf".
func (c *Client) Post(path string, form url.Values) *Response {
	out := url.Values{}
	for k, v := range form {
		out[k] = v
	}
	if _, ok := out["csrf"]; !ok {
		out.Set("csrf", c.CSRF())
	}
	return c.Do("POST", path, "application/x-www-form-urlencoded", strings.NewReader(out.Encode()))
}

// PostJSON submits a JSON body exactly as given.
func (c *Client) PostJSON(path string, body any) *Response {
	raw, err := json.Marshal(body)
	if err != nil {
		c.h.T.Fatal(err)
	}
	return c.Do("POST", path, "application/json", bytes.NewReader(raw))
}

// Do sends any request.
func (c *Client) Do(method, path, contentType string, body io.Reader) *Response {
	c.h.T.Helper()
	req, err := http.NewRequest(method, c.h.URL+path, body)
	if err != nil {
		c.h.T.Fatal(err)
	}
	for k, v := range c.Header {
		req.Header[k] = v
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.h.T.Fatal(err)
	}
	defer resp.Body.Close()
	text, err := io.ReadAll(resp.Body)
	if err != nil {
		c.h.T.Fatal(err)
	}
	return &Response{resp, string(text)}
}

// Want fails the test unless the response has the given status.
func (r *Response) Want(t testing.TB, status int) *Response {
	t.Helper()
	if r.StatusCode != status {
		t.Fatalf("%s %s: status %d, want %d\n%s", r.Request.Method, r.Request.URL.Path, r.StatusCode, status, r.Text)
	}
	return r
}

// JSON decodes the body into v.
func (r *Response) JSON(t testing.TB, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(r.Text), v); err != nil {
		t.Fatalf("decoding %q: %v", r.Text, err)
	}
}
