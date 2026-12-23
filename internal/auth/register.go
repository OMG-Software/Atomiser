package auth

import (
	"database/sql"
	"errors"
	"net/http"
	"net/mail"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/ratelimit"
	"github.com/OMG-Software/Atomiser/internal/roles"
	"github.com/OMG-Software/Atomiser/internal/security"
	"github.com/OMG-Software/Atomiser/internal/web"
)

const (
	maxEmailLength       = 254
	maxDisplayNameLength = 80
)

// Reasons a registration is refused while its transaction is open.
var (
	errInvite     = errors.New("Invite link is invalid, already used, or expired")
	errEmailTaken = errors.New("An account with this email already exists")
)

func (s *Service) registerPage(w http.ResponseWriter, r *http.Request) error {
	return s.renderRegister(w, r, http.StatusOK, r.URL.Query().Get("token"), "")
}

func (s *Service) renderRegister(w http.ResponseWriter, r *http.Request, status int, token, message string) error {
	return s.env.Render(w, r, status, "auth/register.html", web.Data{"Token": token, "Error": message})
}

func (s *Service) register(w http.ResponseWriter, r *http.Request) error {
	if err := s.env.ParseForm(w, r); err != nil {
		return err
	}
	ctx := r.Context()
	token := strings.TrimSpace(r.PostFormValue("token"))
	refuse := func(message string) error {
		return s.renderRegister(w, r, http.StatusBadRequest, token, message)
	}

	// Throttle invite-token guessing from a single source.
	attempt, wait, err := s.limiter.Begin(ctx, ratelimit.Register, "", web.ClientIP(r))
	if err != nil {
		return err
	}
	if wait > 0 {
		return s.renderRegister(w, r, http.StatusTooManyRequests, token, ratelimit.Message(wait))
	}
	inviteID, err := s.usableInvite(r, token)
	if errors.Is(err, errInvite) {
		return refuse(err.Error())
	}
	if err != nil {
		return err
	}
	if err := s.limiter.Release(ctx, attempt); err != nil {
		return err
	}

	email := ratelimit.NormalizeEmail(r.PostFormValue("email"))
	name := strings.TrimSpace(r.PostFormValue("display_name"))
	password := strings.TrimSpace(r.PostFormValue("password"))
	if !validEmail(email) {
		return refuse("Enter a valid email address")
	}
	if n := utf8.RuneCountInString(name); n < 1 || n > maxDisplayNameLength {
		return refuse("Display name must be between 1 and 80 characters")
	}
	if message := security.PasswordPolicyError(password); message != "" {
		return refuse(message)
	}
	hash, err := security.HashPassword(ctx, password) // slow, so not inside the transaction
	if err != nil {
		return err
	}

	var userID int64
	err = db.InTx(ctx, s.env.DB, func(tx *sql.Tx) error {
		// This conditional UPDATE is what enforces max_uses when registrations
		// race for the last use; the check above only gives an early answer.
		claimed, err := changedOne(ctx, tx, `
			UPDATE invites SET used_count = used_count + 1
			WHERE id = ? AND used_count < max_uses AND revoked_at IS NULL`, inviteID)
		if err != nil {
			return err
		}
		if !claimed {
			return errInvite
		}
		err = tx.QueryRowContext(ctx, `
			INSERT INTO users (email, password_hash, display_name, role) VALUES (?, ?, ?, ?)
			ON CONFLICT (email) DO NOTHING RETURNING id`, email, hash, name, roles.Member).Scan(&userID)
		if errors.Is(err, sql.ErrNoRows) {
			return errEmailTaken // rolls the invite claim back
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, "UPDATE invites SET used_by = ? WHERE id = ?", userID, inviteID)
		return err
	})
	if errors.Is(err, errInvite) || errors.Is(err, errEmailTaken) {
		return refuse(err.Error())
	}
	if err != nil {
		return err
	}

	s.env.Audit(r, userID, "registered", "invite", strconv.FormatInt(inviteID, 10))
	if err := s.env.StartSession(w, r, userID); err != nil {
		return err
	}
	web.Redirect(w, "/")
	return nil
}

// usableInvite returns the id of a live invite, or errInvite.
func (s *Service) usableInvite(r *http.Request, token string) (int64, error) {
	var id int64
	var maxUses, used int
	var expires, revoked db.Time
	err := s.env.DB.QueryRowContext(r.Context(),
		"SELECT id, max_uses, used_count, expires_at, revoked_at FROM invites WHERE token_hash = ?",
		security.HashToken(token)).Scan(&id, &maxUses, &used, &expires, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, errInvite
	}
	if err != nil {
		return 0, err
	}
	if revoked.Valid() || used >= maxUses || expires.Before(time.Now()) {
		return 0, errInvite
	}
	return id, nil
}

// validEmail accepts a bare address only, not "Name <address>".
func validEmail(email string) bool {
	addr, err := mail.ParseAddress(email)
	return err == nil && addr.Address == email && len(email) <= maxEmailLength
}
