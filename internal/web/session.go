package web

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/roles"
	"github.com/OMG-Software/Atomiser/internal/security"
)

// Cookie names.
const (
	SessionCookie = "session"
	CSRFCookie    = "csrf"
)

const sessionTTL = 7 * 24 * time.Hour

type ctxKey int

const (
	userKey ctxKey = iota
	csrfKey
)

// User is the signed-in user.
type User struct {
	ID          int64
	SessionID   int64
	Email       string
	DisplayName string // may be empty; use Name for display
	Role        string
	TOTPEnabled bool
	IsBootstrap bool
	CreatedAt   db.Time
}

// Name is the display name, falling back to the email address.
func (u *User) Name() string {
	if u.DisplayName != "" {
		return u.DisplayName
	}
	return u.Email
}

// Has reports whether the user holds at least the given role.
func (u *User) Has(role string) bool { return u != nil && roles.Has(u.Role, role) }

// IsAdmin reports whether the user is an Admin or above.
func (u *User) IsAdmin() bool { return u.Has(roles.Admin) }

// IsConfigurator reports whether the user is a Configurator.
func (u *User) IsConfigurator() bool { return u.Has(roles.Configurator) }

// Require returns a 403 unless the user holds at least the given role.
func (u *User) Require(role string) error {
	if !u.Has(role) {
		return Forbidden("You do not have permission to access this resource.")
	}
	return nil
}

// UserFrom returns the user stored by Env.User, or nil.
func UserFrom(ctx context.Context) *User {
	u, _ := ctx.Value(userKey).(*User)
	return u
}

// CurrentUser resolves the session cookie, or returns nil if nobody is signed
// in. It also records the session as just used.
//
// Only purpose='session' rows count. The sessions table also holds pending
// passkey challenges whose token is handed to anyone who submits an email
// address, so accepting those here would be an authentication bypass.
func (e *Env) CurrentUser(r *http.Request) (*User, error) {
	cookie, err := r.Cookie(SessionCookie)
	if err != nil || cookie.Value == "" {
		return nil, nil
	}
	var u User
	var expires db.Time
	var name sql.NullString
	err = e.DB.QueryRowContext(r.Context(), `
		SELECT s.id, s.expires_at, u.id, u.email, u.display_name, u.role, u.totp_enabled, u.is_bootstrap, u.created_at
		FROM sessions s JOIN users u ON s.user_id = u.id
		WHERE s.token_hash = ? AND s.purpose = 'session'`, security.HashToken(cookie.Value)).
		Scan(&u.SessionID, &expires, &u.ID, &u.Email, &name, &u.Role, &u.TOTPEnabled, &u.IsBootstrap, &u.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	u.DisplayName = name.String
	if time.Now().After(expires.Time) {
		_, err := e.DB.ExecContext(r.Context(), "DELETE FROM sessions WHERE id = ?", u.SessionID)
		return nil, err
	}
	_, err = e.DB.ExecContext(r.Context(),
		"UPDATE sessions SET last_used_at = ? WHERE id = ?", db.Now(), u.SessionID)
	return &u, err
}

// StartSession creates a login session and sets its cookie.
func (e *Env) StartSession(w http.ResponseWriter, r *http.Request, userID int64) error {
	token := security.NewToken()
	_, err := e.DB.ExecContext(r.Context(), `
		INSERT INTO sessions (token_hash, user_id, expires_at, ip, user_agent, purpose)
		VALUES (?, ?, ?, ?, ?, 'session')`,
		security.HashToken(token), userID, db.Stamp(time.Now().Add(sessionTTL)), ClientIP(r), r.UserAgent())
	if err != nil {
		return err
	}
	http.SetCookie(w, e.cookie(SessionCookie, token, int(sessionTTL/time.Second)))
	return nil
}

// EndSession deletes the request's session, if any, and clears its cookie.
func (e *Env) EndSession(w http.ResponseWriter, r *http.Request) error {
	e.ClearSessionCookie(w)
	cookie, err := r.Cookie(SessionCookie)
	if err != nil {
		return nil
	}
	_, err = e.DB.ExecContext(r.Context(),
		"DELETE FROM sessions WHERE token_hash = ?", security.HashToken(cookie.Value))
	return err
}

// ClearSessionCookie removes the session cookie from the browser.
func (e *Env) ClearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, e.cookie(SessionCookie, "", -1))
}

func (e *Env) cookie(name, value string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name: name, Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: e.Cfg.Production, SameSite: http.SameSiteLaxMode,
	}
}

// maxFormBytes bounds an ordinary form or JSON body. Uploads do not use it.
const maxFormBytes = 1 << 20

// ParseForm reads a bounded form body and verifies its CSRF token. Every
// state-changing form handler must call it before doing anything else.
func (e *Env) ParseForm(w http.ResponseWriter, r *http.Request) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	var err error
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		err = r.ParseMultipartForm(maxFormBytes)
	} else {
		err = r.ParseForm()
	}
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		return err
	}
	if err != nil {
		return BadRequest("Malformed form data")
	}
	return CheckCSRF(r, r.PostFormValue("csrf"))
}

// LimitBody caps a non-form request body at the size ParseForm allows.
func LimitBody(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
}

// CheckCSRF verifies a submitted token against the csrf cookie.
func CheckCSRF(r *http.Request, token string) error {
	cookie, err := r.Cookie(CSRFCookie)
	if err != nil || !security.Equal(token, cookie.Value) {
		return Forbidden("Invalid CSRF token")
	}
	return nil
}

// ClientIP is the address used for throttling and auditing.
//
// Proxy headers are believed only when the connection itself came from this
// machine (a unix socket or loopback). X-Real-IP is preferred because nginx
// overwrites it, whereas X-Forwarded-For keeps whatever the client sent and
// only its last entry was written by the proxy.
func ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer := net.ParseIP(host)
	if peer != nil && !peer.IsLoopback() {
		return host
	}
	if ip := net.ParseIP(strings.TrimSpace(r.Header.Get("X-Real-IP"))); ip != nil {
		return ip.String()
	}
	forwarded := r.Header.Values("X-Forwarded-For")
	if len(forwarded) > 0 {
		hops := strings.Split(forwarded[len(forwarded)-1], ",")
		if ip := net.ParseIP(strings.TrimSpace(hops[len(hops)-1])); ip != nil {
			return ip.String()
		}
	}
	if peer != nil {
		return host
	}
	return "" // unix socket with no proxy headers
}

// SafeNext returns next if it is a plain local path, otherwise "/".
func SafeNext(next string) string {
	next = strings.TrimSpace(next)
	if !strings.HasPrefix(next, "/") || strings.Contains(next, "//") || strings.ContainsAny(next, ":\\") ||
		strings.ContainsFunc(next, func(c rune) bool { return c < 0x20 || c == 0x7f }) {
		return "/"
	}
	if u, err := url.Parse(next); err != nil || u.Host != "" {
		return "/"
	}
	return next
}

// Audit records an action. userID 0 means nobody was signed in. A failure is
// logged rather than returned: the action itself has already happened.
func (e *Env) Audit(r *http.Request, userID int64, action, targetType, targetID string) {
	if err := AuditTx(e.DB, r, userID, action, targetType, targetID); err != nil {
		e.Log.Error("audit write failed", "action", action, "error", err)
	}
}

// AuditTx records an action as part of a transaction.
func AuditTx(q db.Querier, r *http.Request, userID int64, action, targetType, targetID string) error {
	null := func(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }
	_, err := q.ExecContext(context.WithoutCancel(r.Context()), `
		INSERT INTO audit_log (user_id, action, target_type, target_id, ip, user_agent)
		VALUES (?, ?, ?, ?, ?, ?)`,
		sql.NullInt64{Int64: userID, Valid: userID != 0}, action,
		null(targetType), null(targetID), null(ClientIP(r)), null(r.UserAgent()))
	return err
}
