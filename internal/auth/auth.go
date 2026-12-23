// Package auth serves login, registration, password reset, TOTP and passkeys.
package auth

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"unicode/utf8"

	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/mail"
	"github.com/OMG-Software/Atomiser/internal/notify"
	"github.com/OMG-Software/Atomiser/internal/ratelimit"
	"github.com/OMG-Software/Atomiser/internal/security"
	"github.com/OMG-Software/Atomiser/internal/web"
)

// Service serves the /auth routes.
type Service struct {
	env      *web.Env
	mailer   *mail.Mailer
	notify   *notify.Service
	limiter  *ratelimit.Limiter
	totp     totpVerifier
	webauthn *webauthn.WebAuthn // nil when passkeys are disabled
	decoyKey []byte
}

// New returns a Service. An unusable WEBAUTHN_RP_ID disables passkeys and is
// logged, rather than taking down a site whose password logins still work.
func New(env *web.Env, m *mail.Mailer, n *notify.Service, l *ratelimit.Limiter) *Service {
	wa, err := newWebAuthn(env.Cfg, env.Log)
	if err != nil {
		env.Log.Error("passkeys are disabled", "error", err)
	}
	key := env.Cfg.SecretKey
	if key == "" {
		key = security.NewToken()
	}
	return &Service{
		env: env, mailer: m, notify: n, limiter: l,
		totp:     totpVerifier{used: map[int64]uint64{}},
		webauthn: wa,
		decoyKey: []byte(key),
	}
}

// Register adds the routes.
func (s *Service) Register(mux *http.ServeMux) {
	public := func(pattern string, h web.HandlerFunc) { mux.Handle(pattern, s.env.Handle(h)) }
	user := func(pattern string, h web.UserHandlerFunc) { mux.Handle(pattern, s.env.User(h)) }

	public("GET /auth/login", s.loginPage)
	public("POST /auth/login", s.login)
	public("GET /auth/logout", s.logout)
	public("GET /auth/register", s.registerPage)
	public("POST /auth/register", s.register)
	public("GET /auth/forgot", s.forgotPage)
	public("POST /auth/forgot", s.forgot)
	public("GET /auth/reset", s.resetPage)
	public("POST /auth/reset", s.reset)

	user("GET /auth/totp/setup", s.totpPage)
	user("POST /auth/totp/setup", s.totpEnable)

	user("GET /auth/passkeys", s.passkeysPage)
	user("POST /auth/passkeys/{id}/delete", s.passkeyDelete)
	if s.webauthn == nil {
		disabled := s.json(func(http.ResponseWriter, *http.Request) error {
			return web.Error(http.StatusServiceUnavailable, "Passkeys are not available on this site.")
		})
		public("POST /auth/passkey/", disabled)
		return
	}
	user("POST /auth/passkey/register/options", s.userJSON(s.passkeyRegisterOptions))
	user("POST /auth/passkey/register", s.userJSON(s.passkeyRegister))
	public("POST /auth/passkey/login/options", s.json(s.passkeyLoginOptions))
	public("POST /auth/passkey/login", s.json(s.passkeyLogin))
}

// account is the part of a users row that signing in needs.
type account struct {
	id           int64
	email        string
	passwordHash string
	totpEnabled  bool
	totpSecret   string
}

// accountByEmail returns nil if there is no such account.
func accountByEmail(ctx context.Context, q db.Querier, email string) (*account, error) {
	var a account
	var secret sql.NullString
	err := q.QueryRowContext(ctx,
		"SELECT id, email, password_hash, totp_enabled, totp_secret FROM users WHERE email = ?",
		ratelimit.NormalizeEmail(email)).Scan(&a.id, &a.email, &a.passwordHash, &a.totpEnabled, &secret)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	a.totpSecret = secret.String
	return &a, err
}

const maxPasswordLength = 128

// passwordError explains why a new password is unacceptable, or returns "".
func passwordError(password string) string {
	if utf8.RuneCountInString(password) > maxPasswordLength {
		return "Password must be at most 128 characters"
	}
	return security.PasswordPolicyError(password)
}

// changedOne reports whether a conditional UPDATE or INSERT took effect.
func changedOne(ctx context.Context, q db.Querier, query string, args ...any) (bool, error) {
	res, err := q.ExecContext(ctx, query, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}
