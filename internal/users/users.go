// Package users serves profiles and session management.
package users

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/mail"
	"github.com/OMG-Software/Atomiser/internal/notify"
	"github.com/OMG-Software/Atomiser/internal/security"
	"github.com/OMG-Software/Atomiser/internal/web"
)

const maxDisplayName = 80

// Service serves the profile routes.
type Service struct {
	env    *web.Env
	mailer *mail.Mailer
	notify *notify.Service
}

// New returns a Service.
func New(env *web.Env, m *mail.Mailer, n *notify.Service) *Service { return &Service{env, m, n} }

// Register adds the routes.
func (s *Service) Register(mux *http.ServeMux) {
	mux.Handle("GET /profile", s.env.User(func(w http.ResponseWriter, r *http.Request, user *web.User) error {
		return s.renderOwn(w, r, user, http.StatusOK, "")
	}))
	mux.Handle("POST /profile", s.env.User(s.updateProfile))
	mux.Handle("POST /profile/password", s.env.User(s.changePassword))
	mux.Handle("POST /profile/sessions/{id}/revoke", s.env.User(s.revokeSession))
	mux.Handle("POST /profile/sessions/revoke-others", s.env.User(s.revokeOtherSessions))
	mux.Handle("GET /u/{id}", s.env.User(s.showUser))
}

type profile struct {
	ID        int64
	Name      string
	CreatedAt db.Time
}

type video struct {
	UUID, Title, Visibility, Status string
	CreatedAt                       db.Time
	HasThumbnail                    bool
	Duration                        int64
}

type session struct {
	ID                               int64
	IP, UserAgent                    string
	CreatedAt, LastUsedAt, ExpiresAt db.Time
}

// renderOwn renders the signed-in user's profile, with its settings.
func (s *Service) renderOwn(w http.ResponseWriter, r *http.Request, user *web.User, status int, passwordError string) error {
	videos, err := s.videosOf(r.Context(), user.ID, true)
	if err != nil {
		return err
	}
	sessions, err := s.activeSessions(r.Context(), user.ID)
	if err != nil {
		return err
	}
	subscribed, err := s.notify.Preference(r.Context(), user.ID)
	if err != nil {
		return err
	}
	return s.env.Render(w, r, status, "users/profile.html", web.Data{
		"Profile":         profile{user.ID, user.Name(), user.CreatedAt},
		"Own":             true,
		"Videos":          videos,
		"Sessions":        sessions,
		"NotifyNewVideos": subscribed,
		"MailEnabled":     s.mailer.Enabled(),
		"PasswordError":   passwordError,
	})
}

// showUser renders anyone's profile.
func (s *Service) showUser(w http.ResponseWriter, r *http.Request, user *web.User) error {
	notFound := web.NotFound("User not found")
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return notFound
	}
	if id == user.ID {
		return s.renderOwn(w, r, user, http.StatusOK, "")
	}
	p := profile{ID: id}
	var email string
	err = s.env.DB.QueryRowContext(r.Context(),
		"SELECT COALESCE(display_name, ''), email, created_at FROM users WHERE id = ?", id).
		Scan(&p.Name, &email, &p.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return notFound
	}
	if err != nil {
		return err
	}
	if p.Name == "" {
		// Members must not learn each other's address. Admins can list them all.
		if user.IsAdmin() {
			p.Name = email
		} else {
			p.Name = fmt.Sprintf("Member #%d", id)
		}
	}
	videos, err := s.videosOf(r.Context(), id, user.IsAdmin())
	if err != nil {
		return err
	}
	return s.env.Render(w, r, http.StatusOK, "users/profile.html", web.Data{
		"Profile": p,
		"Own":     false,
		"Videos":  videos,
	})
}

func (s *Service) videosOf(ctx context.Context, ownerID int64, includePrivate bool) ([]video, error) {
	rows, err := s.env.DB.QueryContext(ctx, `
		SELECT uuid, title, visibility, status, created_at,
		       COALESCE(thumbnail_path, '') != '', COALESCE(duration_seconds, 0)
		FROM videos WHERE owner_id = ? AND (visibility = 'site' OR ?)
		ORDER BY created_at DESC, id DESC`, ownerID, includePrivate)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var videos []video
	for rows.Next() {
		var v video
		if err := rows.Scan(&v.UUID, &v.Title, &v.Visibility, &v.Status, &v.CreatedAt, &v.HasThumbnail, &v.Duration); err != nil {
			return nil, err
		}
		videos = append(videos, v)
	}
	return videos, rows.Err()
}

// activeSessions lists a user's live logins, most recently used first. Pending
// passkey challenges share the table but are not logins.
func (s *Service) activeSessions(ctx context.Context, userID int64) ([]session, error) {
	rows, err := s.env.DB.QueryContext(ctx, `
		SELECT id, created_at, last_used_at, expires_at, COALESCE(ip, ''), COALESCE(user_agent, '')
		FROM sessions WHERE user_id = ? AND purpose = 'session' AND expires_at > ?
		ORDER BY last_used_at DESC, id DESC`, userID, db.Now())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var sessions []session
	for rows.Next() {
		var v session
		if err := rows.Scan(&v.ID, &v.CreatedAt, &v.LastUsedAt, &v.ExpiresAt, &v.IP, &v.UserAgent); err != nil {
			return nil, err
		}
		sessions = append(sessions, v)
	}
	return sessions, rows.Err()
}

func (s *Service) updateProfile(w http.ResponseWriter, r *http.Request, user *web.User) error {
	if err := s.env.ParseForm(w, r); err != nil {
		return err
	}
	if !r.PostForm.Has("display_name") {
		return web.BadRequest("Display name is missing")
	}
	name := strings.TrimSpace(r.PostFormValue("display_name"))
	if utf8.RuneCountInString(name) > maxDisplayName {
		return web.BadRequest(fmt.Sprintf("Display name must be at most %d characters", maxDisplayName))
	}
	if _, err := s.env.DB.ExecContext(r.Context(), "UPDATE users SET display_name = ? WHERE id = ?", name, user.ID); err != nil {
		return err
	}
	// An unchecked box is simply absent from the body, which looks the same as
	// the box never having been offered. It is only offered when mail works.
	if s.mailer.Enabled() {
		if err := s.notify.SetPreference(r.Context(), user.ID, r.PostFormValue("notify_new_videos") != ""); err != nil {
			return err
		}
	}
	web.Redirect(w, "/profile")
	return nil
}

func (s *Service) changePassword(w http.ResponseWriter, r *http.Request, user *web.User) error {
	if err := s.env.ParseForm(w, r); err != nil {
		return err
	}
	ctx := r.Context()
	current := r.PostFormValue("current_password")
	password := strings.TrimSpace(r.PostFormValue("new_password"))

	var stored string
	if err := s.env.DB.QueryRowContext(ctx, "SELECT password_hash FROM users WHERE id = ?", user.ID).Scan(&stored); err != nil {
		return err
	}
	var problem string
	switch {
	case !security.VerifyPassword(ctx, current, stored):
		problem = "Current password is incorrect."
	case password != strings.TrimSpace(r.PostFormValue("confirm_password")):
		problem = "New password and confirmation do not match."
	case password == strings.TrimSpace(current):
		problem = "New password must be different from your current password."
	default:
		problem = security.PasswordPolicyError(password)
	}
	if problem != "" {
		return s.renderOwn(w, r, user, http.StatusBadRequest, problem)
	}

	hash, err := security.HashPassword(ctx, password)
	if err != nil {
		return err
	}
	// Whoever knew the old password may still be signed in somewhere, or hold an
	// unused reset link.
	err = db.InTx(ctx, s.env.DB, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE users SET password_hash = ? WHERE id = ?", hash, user.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE user_id = ? AND id != ?", user.ID, user.SessionID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			"UPDATE password_resets SET used_at = ? WHERE user_id = ? AND used_at IS NULL", db.Now(), user.ID)
		return err
	})
	if err != nil {
		return err
	}
	s.env.Audit(r, user.ID, "password_changed", "", "")
	web.Redirect(w, "/profile?password_changed=1")
	return nil
}

// revokeSession signs out one of the user's own sessions.
func (s *Service) revokeSession(w http.ResponseWriter, r *http.Request, user *web.User) error {
	if err := s.env.ParseForm(w, r); err != nil {
		return err
	}
	notFound := web.NotFound("Session not found")
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return notFound
	}
	// Matching on user_id stops one user revoking another's session by guessing
	// its id.
	res, err := s.env.DB.ExecContext(r.Context(),
		"DELETE FROM sessions WHERE id = ? AND user_id = ? AND purpose = 'session'", id, user.ID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return notFound
	}
	s.env.Audit(r, user.ID, "session_revoked", "session", strconv.FormatInt(id, 10))

	if id == user.SessionID { // that was a logout
		s.env.ClearSessionCookie(w)
		web.Redirect(w, "/auth/login")
		return nil
	}
	web.Redirect(w, "/profile?sessions_revoked=1")
	return nil
}

func (s *Service) revokeOtherSessions(w http.ResponseWriter, r *http.Request, user *web.User) error {
	if err := s.env.ParseForm(w, r); err != nil {
		return err
	}
	res, err := s.env.DB.ExecContext(r.Context(),
		"DELETE FROM sessions WHERE user_id = ? AND id != ? AND purpose = 'session'", user.ID, user.SessionID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	s.env.Audit(r, user.ID, "sessions_revoked", "user", strconv.FormatInt(user.ID, 10))
	web.Redirect(w, fmt.Sprintf("/profile?sessions_revoked=%d", n))
	return nil
}
