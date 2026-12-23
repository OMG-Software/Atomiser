package auth

import (
	"context"
	"net/http"
	"strings"

	"github.com/OMG-Software/Atomiser/internal/ratelimit"
	"github.com/OMG-Software/Atomiser/internal/security"
	"github.com/OMG-Software/Atomiser/internal/web"
)

func (s *Service) loginPage(w http.ResponseWriter, r *http.Request) error {
	return s.renderLogin(w, r, http.StatusOK, r.URL.Query().Get("next"), "")
}

func (s *Service) renderLogin(w http.ResponseWriter, r *http.Request, status int, next, message string) error {
	return s.env.Render(w, r, status, "auth/login.html", web.Data{"Next": web.SafeNext(next), "Error": message})
}

func (s *Service) login(w http.ResponseWriter, r *http.Request) error {
	if err := s.env.ParseForm(w, r); err != nil {
		return err
	}
	ctx := r.Context()
	email, password, next := r.PostFormValue("email"), r.PostFormValue("password"), r.PostFormValue("next")
	if strings.TrimSpace(email) == "" || password == "" {
		return s.renderLogin(w, r, http.StatusBadRequest, next, "Enter your email address and password")
	}

	// Throttle before touching the password hash: Argon2 is deliberately
	// expensive, so an unthrottled endpoint is also a cheap way to burn CPU.
	attempt, wait, err := s.limiter.Begin(ctx, ratelimit.Login, email, web.ClientIP(r))
	if err != nil {
		return err
	}
	if wait > 0 {
		s.env.Audit(r, 0, "login_throttled", "email", auditEmail(email))
		return s.renderLogin(w, r, http.StatusTooManyRequests, next, ratelimit.Message(wait))
	}

	user, err := accountByEmail(ctx, s.env.DB, email)
	if err != nil {
		return err
	}
	if !checkPassword(ctx, user, password) {
		var id int64
		if user != nil {
			id = user.id
		}
		return s.loginFailed(w, r, id, email, next, "Invalid email or password")
	}
	// A wrong second factor counts as a failure too, otherwise the code could be
	// brute-forced once a password is known.
	if user.totpEnabled && !s.totp.verifyOnce(user.id, user.totpSecret, r.PostFormValue("totp_code")) {
		return s.loginFailed(w, r, user.id, email, next, "Invalid two-factor code")
	}

	if err := s.signIn(w, r, user.id, user.email, attempt); err != nil {
		return err
	}
	s.env.Audit(r, user.id, "login", "", "")
	web.Redirect(w, web.SafeNext(next))
	return nil
}

func (s *Service) loginFailed(w http.ResponseWriter, r *http.Request, userID int64, email, next, message string) error {
	s.env.Audit(r, userID, "login_failed", "", "")
	if err := s.limiter.ApplyLockout(r.Context(), email); err != nil {
		return err
	}
	return s.renderLogin(w, r, http.StatusUnauthorized, next, message)
}

// signIn clears the throttle for a proven account and starts its session.
func (s *Service) signIn(w http.ResponseWriter, r *http.Request, userID int64, email string, attempt ratelimit.Attempt) error {
	ctx := r.Context()
	if err := s.limiter.Release(ctx, attempt); err != nil {
		return err
	}
	if err := s.limiter.Unlock(ctx, email); err != nil {
		return err
	}
	if err := s.limiter.Prune(ctx); err != nil {
		return err
	}
	return s.env.StartSession(w, r, userID)
}

// checkPassword verifies a password, taking as long for an unknown account
// (nil) as for a known one.
//
// Passwords are trimmed when they are set, so the trimmed form is accepted too: a
// pasted trailing space should not matter. The form as typed is tried first
// because older hashes may have been made from untrimmed input.
func checkPassword(ctx context.Context, user *account, password string) bool {
	candidates := []string{password}
	if trimmed := strings.TrimSpace(password); trimmed != password {
		candidates = append(candidates, trimmed)
	}
	for _, candidate := range candidates {
		if user == nil {
			security.BurnPasswordCheck(ctx, candidate)
		} else if security.VerifyPassword(ctx, candidate, user.passwordHash) {
			return true
		}
	}
	return false
}

// auditEmail bounds a submitted address, which may be anything at all.
func auditEmail(email string) string {
	r := []rune(ratelimit.NormalizeEmail(email))
	return string(r[:min(maxEmailLength, len(r))])
}

func (s *Service) logout(w http.ResponseWriter, r *http.Request) error {
	if err := s.env.EndSession(w, r); err != nil {
		return err
	}
	web.Redirect(w, "/")
	return nil
}
