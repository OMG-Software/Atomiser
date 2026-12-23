package admin

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/roles"
	"github.com/OMG-Software/Atomiser/internal/security"
	"github.com/OMG-Software/Atomiser/internal/web"
)

type listedUser struct {
	ID                       int64
	Email, DisplayName, Role string
	CreatedAt                db.Time
	TOTPEnabled, IsBootstrap bool
	Sessions                 int
}

func (s *Service) listUsers(w http.ResponseWriter, r *http.Request, _ *web.User) error {
	users, err := collect(r.Context(), s.env.DB, func(rows *sql.Rows, u *listedUser) error {
		return rows.Scan(&u.ID, &u.Email, &u.DisplayName, &u.Role, &u.CreatedAt, &u.TOTPEnabled, &u.IsBootstrap, &u.Sessions)
	}, `
		SELECT u.id, u.email, COALESCE(u.display_name, ''), u.role, u.created_at, u.totp_enabled, u.is_bootstrap,
		       (SELECT COUNT(*) FROM sessions s
		         WHERE s.user_id = u.id AND s.purpose = 'session' AND s.expires_at > ?)
		FROM users u ORDER BY u.created_at DESC, u.id DESC`, db.Now())
	if err != nil {
		return err
	}
	return s.env.Render(w, r, http.StatusOK, "admin/users.html", web.Data{"Users": users})
}

// target is the account an action is aimed at.
type target struct {
	ID          int64
	Email, Role string
	IsBootstrap bool
}

func (t target) isConfigurator() bool { return roles.Has(t.Role, roles.Configurator) }

// loadTarget reads the user named in the path. A malformed id is just another
// user that does not exist.
func loadTarget(r *http.Request, q db.Querier) (target, error) {
	notFound := web.NotFound("User not found")
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return target{}, notFound
	}
	t := target{ID: id}
	err = q.QueryRowContext(r.Context(), "SELECT email, role, is_bootstrap FROM users WHERE id = ?", id).
		Scan(&t.Email, &t.Role, &t.IsBootstrap)
	if errors.Is(err, sql.ErrNoRows) {
		return t, notFound
	}
	return t, err
}

func (s *Service) changeRole(w http.ResponseWriter, r *http.Request, user *web.User) error {
	if err := s.env.ParseForm(w, r); err != nil {
		return err
	}
	role := r.PostFormValue("role")
	if role != roles.Admin && role != roles.Member {
		return web.BadRequest("Invalid role")
	}
	var t target
	err := db.InTx(r.Context(), s.env.DB, func(tx *sql.Tx) error {
		var err error
		if t, err = loadTarget(r, tx); err != nil {
			return err
		}
		if t.IsBootstrap {
			return web.Forbidden("The bootstrap user's role cannot be changed")
		}
		if t.isConfigurator() {
			return web.Forbidden("A Configurator's role cannot be changed")
		}
		_, err = tx.ExecContext(r.Context(), "UPDATE users SET role = ? WHERE id = ?", role, t.ID)
		return err
	})
	if err != nil {
		return err
	}
	s.env.Audit(r, user.ID, "role_changed", "user", fmt.Sprintf("%d:%s->%s", t.ID, t.Role, role))
	web.Redirect(w, "/admin/users")
	return nil
}

func (s *Service) deleteUser(w http.ResponseWriter, r *http.Request, user *web.User) error {
	if err := s.env.ParseForm(w, r); err != nil {
		return err
	}
	t, err := loadTarget(r, s.env.DB)
	if err != nil {
		return err
	}
	if t.IsBootstrap {
		return web.Forbidden("The bootstrap user cannot be deleted")
	}
	if t.isConfigurator() {
		if err := user.Require(roles.Configurator); err != nil {
			return err
		}
	}
	if t.ID == user.ID {
		return web.BadRequest("You cannot delete yourself")
	}
	// Finish even if the browser goes away.
	if err := s.purgeUser(context.WithoutCancel(r.Context()), t.ID); err != nil {
		return err
	}
	s.env.Audit(r, user.ID, "user_deleted", "user", strconv.FormatInt(t.ID, 10))
	web.Redirect(w, "/admin/users")
	return nil
}

// purgeUser deletes a user's videos, files included, and then the user.
//
// The final DELETE would cascade to any remaining video rows and orphan their
// files, so it only applies once there are none. An upload finishing in the
// meantime sends us round again.
func (s *Service) purgeUser(ctx context.Context, id int64) error {
	for {
		owned, err := collect(ctx, s.env.DB, func(rows *sql.Rows, v *int64) error { return rows.Scan(v) },
			"SELECT id FROM videos WHERE owner_id = ?", id)
		if err != nil {
			return err
		}
		for _, video := range owned {
			if err := s.videos.Delete(ctx, video); err != nil {
				return fmt.Errorf("deleting video %d of user %d: %w", video, id, err)
			}
		}
		res, err := s.env.DB.ExecContext(ctx, `
			DELETE FROM users WHERE id = ? AND NOT EXISTS (SELECT 1 FROM videos WHERE owner_id = users.id)`, id)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n > 0 {
			return err
		}
		var exists bool
		if err := s.env.DB.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM users WHERE id = ?)", id).Scan(&exists); err != nil {
			return err
		}
		if !exists { // someone else deleted the user first
			return web.NotFound("User not found")
		}
	}
}

// forceLogout signs a user out everywhere.
func (s *Service) forceLogout(w http.ResponseWriter, r *http.Request, user *web.User) error {
	if err := s.env.ParseForm(w, r); err != nil {
		return err
	}
	t, err := loadTarget(r, s.env.DB)
	if err != nil {
		return err
	}
	if t.IsBootstrap || t.isConfigurator() {
		if err := user.Require(roles.Configurator); err != nil {
			return err
		}
	}
	res, err := s.env.DB.ExecContext(r.Context(), "DELETE FROM sessions WHERE user_id = ? AND purpose = 'session'", t.ID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	s.env.Audit(r, user.ID, "sessions_revoked", "user", strconv.FormatInt(t.ID, 10))
	web.Redirect(w, fmt.Sprintf("/admin/users?logged_out=%d", n))
	return nil
}

// resetPassword replaces a user's password with a generated one and shows it
// once, to be delivered out of band. It must never reach a log or a URL.
func (s *Service) resetPassword(w http.ResponseWriter, r *http.Request, user *web.User) error {
	if err := s.env.ParseForm(w, r); err != nil {
		return err
	}
	t, err := loadTarget(r, s.env.DB)
	if err != nil {
		return err
	}
	if t.IsBootstrap {
		return web.Forbidden("The bootstrap user's password cannot be reset by an admin")
	}
	// A plain admin learning a Configurator's password would be a privilege
	// escalation.
	if t.isConfigurator() {
		if err := user.Require(roles.Configurator); err != nil {
			return err
		}
	}
	// The profile page asks for the current password; this route does not.
	if t.ID == user.ID {
		return web.BadRequest("Use your profile to change your own password")
	}

	ctx := r.Context()
	password := security.GeneratePassword()
	hash, err := security.HashPassword(ctx, password)
	if err != nil {
		return err
	}
	// First, because failing after the password has changed would lose it.
	if err := s.limiter.Unlock(ctx, t.Email); err != nil {
		return err
	}
	err = db.InTx(ctx, s.env.DB, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE users SET password_hash = ? WHERE id = ?", hash, t.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE user_id = ?", t.ID); err != nil {
			return err
		}
		// A reset link that is still outstanding would undo this.
		_, err := tx.ExecContext(ctx,
			"UPDATE password_resets SET used_at = ? WHERE user_id = ? AND used_at IS NULL", db.Now(), t.ID)
		return err
	})
	if err != nil {
		return err
	}
	s.env.Audit(r, user.ID, "password_reset", "user", strconv.FormatInt(t.ID, 10))

	w.Header().Set("Cache-Control", "no-store")
	return s.env.Render(w, r, http.StatusOK, "admin/reset_password_result.html", web.Data{"NewPassword": password})
}
