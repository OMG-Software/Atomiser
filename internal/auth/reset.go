package auth

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/mail"
	"github.com/OMG-Software/Atomiser/internal/ratelimit"
	"github.com/OMG-Software/Atomiser/internal/security"
	"github.com/OMG-Software/Atomiser/internal/web"
)

// canRecover reports whether reset links can be emailed. That needs SITE_URL as
// well as a mail server: the only other source of a hostname is the Host header,
// and mailing a live token to whatever domain the requester names would hand them
// the account.
func (s *Service) canRecover() bool { return s.mailer.Enabled() && s.mailer.LinksAvailable() }

func (s *Service) forgotPage(w http.ResponseWriter, r *http.Request) error {
	return s.renderForgot(w, r, http.StatusOK, false, "")
}

func (s *Service) renderForgot(w http.ResponseWriter, r *http.Request, status int, sent bool, message string) error {
	return s.env.Render(w, r, status, "auth/forgot.html",
		web.Data{"MailEnabled": s.canRecover(), "Sent": sent, "Error": message})
}

func (s *Service) forgot(w http.ResponseWriter, r *http.Request) error {
	if err := s.env.ParseForm(w, r); err != nil {
		return err
	}
	if !s.canRecover() {
		if s.mailer.Enabled() {
			s.env.Log.Error("SITE_URL is not set, so password reset links cannot be built safely; refusing the request")
		}
		return s.renderForgot(w, r, http.StatusBadRequest, false,
			"Password recovery by email is not available on this site. Please ask an admin to reset your password.")
	}
	ctx := r.Context()
	email := r.PostFormValue("email")
	if strings.TrimSpace(email) == "" {
		return s.renderForgot(w, r, http.StatusBadRequest, false, "Enter your email address")
	}

	token := security.NewToken()
	link, err := s.mailer.Link("/auth/reset?token=" + url.QueryEscape(token))
	if err != nil {
		return err
	}
	title := s.env.SiteTitle(ctx)
	// Every request stays counted, whether or not the address exists, so the
	// throttle cannot be used to probe for accounts either.
	_, wait, err := s.limiter.BeginWith(ctx, ratelimit.Forgot, email, web.ClientIP(r), func(tx *sql.Tx, _ ratelimit.Attempt) error {
		user, err := accountByEmail(ctx, tx, email)
		if err != nil || user == nil {
			return err
		}
		if err := s.queueReset(r, tx, user, token, link, title); err != nil {
			return err
		}
		return web.AuditTx(tx, r, user.id, "password_reset_requested", "", "")
	})
	if err != nil {
		return err
	}
	if wait > 0 {
		return s.renderForgot(w, r, http.StatusTooManyRequests, false, ratelimit.Message(wait))
	}
	return s.renderForgot(w, r, http.StatusOK, true, "") // identical either way
}

// queueReset replaces any outstanding reset link with a new one and queues the
// email. Sending it here instead would make the response slower for registered
// addresses, revealing which exist.
func (s *Service) queueReset(r *http.Request, tx *sql.Tx, user *account, token, link, siteTitle string) error {
	ctx, ttl := r.Context(), s.env.Cfg.PasswordResetTTL
	if err := cancelResets(ctx, tx, user.id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO password_resets (token_hash, user_id, expires_at, requested_ip) VALUES (?, ?, ?, ?)`,
		security.HashToken(token), user.id, db.Stamp(time.Now().Add(ttl)), web.ClientIP(r))
	if err != nil {
		return err
	}
	msg := mail.PasswordReset(user.email, link, siteTitle, int(ttl/time.Minute))
	_, err = s.notify.Enqueue(ctx, tx, "password_reset", user.id, msg)
	return err
}

// cancelResets makes every outstanding reset link of a user unusable.
func cancelResets(ctx context.Context, tx *sql.Tx, userID int64) error {
	_, err := tx.ExecContext(ctx,
		"UPDATE password_resets SET used_at = ? WHERE user_id = ? AND used_at IS NULL", db.Now(), userID)
	return err
}

type resetRequest struct {
	id, userID int64
	email      string
}

// usableReset looks up a reset token, returning nil if it cannot be used.
func (s *Service) usableReset(ctx context.Context, token string) (*resetRequest, error) {
	var req resetRequest
	var expires, used db.Time
	err := s.env.DB.QueryRowContext(ctx, `
		SELECT r.id, r.user_id, r.expires_at, r.used_at, u.email
		FROM password_resets r JOIN users u ON r.user_id = u.id
		WHERE r.token_hash = ?`, security.HashToken(token)).
		Scan(&req.id, &req.userID, &expires, &used, &req.email)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if used.Valid() || expires.Before(time.Now()) {
		return nil, nil
	}
	return &req, nil
}

func (s *Service) renderReset(w http.ResponseWriter, r *http.Request, status int, token string, valid bool, message string) error {
	return s.env.Render(w, r, status, "auth/reset.html",
		web.Data{"Token": token, "Valid": valid, "Error": message})
}

func (s *Service) resetPage(w http.ResponseWriter, r *http.Request) error {
	token := strings.TrimSpace(r.URL.Query().Get("token"))
	req, err := s.usableReset(r.Context(), token)
	if err != nil {
		return err
	}
	if req == nil {
		return s.renderReset(w, r, http.StatusBadRequest, token, false, "")
	}
	return s.renderReset(w, r, http.StatusOK, token, true, "")
}

func (s *Service) reset(w http.ResponseWriter, r *http.Request) error {
	if err := s.env.ParseForm(w, r); err != nil {
		return err
	}
	ctx := r.Context()
	token := strings.TrimSpace(r.PostFormValue("token"))
	req, err := s.usableReset(ctx, token)
	if err != nil {
		return err
	}
	if req == nil {
		return s.renderReset(w, r, http.StatusBadRequest, token, false, "")
	}

	password := strings.TrimSpace(r.PostFormValue("password"))
	message := security.PasswordPolicyError(password)
	if password != strings.TrimSpace(r.PostFormValue("confirm_password")) {
		message = "The two passwords do not match."
	}
	if message != "" {
		return s.renderReset(w, r, http.StatusBadRequest, token, true, message)
	}
	hash, err := security.HashPassword(ctx, password)
	if err != nil {
		return err
	}

	var claimed bool
	err = db.InTx(ctx, s.env.DB, func(tx *sql.Tx) error {
		// The conditional UPDATE is what makes the token single use.
		claimed, err = changedOne(ctx, tx,
			"UPDATE password_resets SET used_at = ? WHERE id = ? AND used_at IS NULL", db.Now(), req.id)
		if err != nil || !claimed {
			return err
		}
		if err := cancelResets(ctx, tx, req.userID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE users SET password_hash = ? WHERE id = ?", hash, req.userID); err != nil {
			return err
		}
		// A reset is exactly the moment existing sessions should end.
		_, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE user_id = ?", req.userID)
		return err
	})
	if err != nil {
		return err
	}
	if !claimed {
		return s.renderReset(w, r, http.StatusBadRequest, token, false, "")
	}
	if err := s.limiter.Unlock(ctx, req.email); err != nil {
		return err
	}
	s.env.Audit(r, req.userID, "password_reset_completed", "", "")
	web.Redirect(w, "/auth/login?reset=1")
	return nil
}
