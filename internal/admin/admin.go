// Package admin serves the admin panel.
package admin

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/mail"
	"github.com/OMG-Software/Atomiser/internal/ratelimit"
	"github.com/OMG-Software/Atomiser/internal/roles"
	"github.com/OMG-Software/Atomiser/internal/videos"
	"github.com/OMG-Software/Atomiser/internal/web"
)

// Service serves the admin routes.
type Service struct {
	env     *web.Env
	mailer  *mail.Mailer
	videos  *videos.Service
	limiter *ratelimit.Limiter
}

// New returns a Service.
func New(env *web.Env, m *mail.Mailer, v *videos.Service, l *ratelimit.Limiter) *Service {
	return &Service{env, m, v, l}
}

// Register adds the routes.
func (s *Service) Register(mux *http.ServeMux) {
	admin := func(pattern string, h web.UserHandlerFunc) { mux.Handle(pattern, s.env.Role(roles.Admin, h)) }
	configurator := func(pattern string, h web.UserHandlerFunc) {
		mux.Handle(pattern, s.env.Role(roles.Configurator, h))
	}

	mux.HandleFunc("GET /admin", func(w http.ResponseWriter, _ *http.Request) { web.Redirect(w, "/admin/") })
	admin("GET /admin/{$}", s.dashboard)
	admin("GET /admin/audit", s.auditLog)

	admin("GET /admin/users", s.listUsers)
	configurator("POST /admin/users/{id}/role", s.changeRole)
	admin("POST /admin/users/{id}/delete", s.deleteUser)
	admin("POST /admin/users/{id}/logout", s.forceLogout)
	admin("POST /admin/users/{id}/reset-password", s.resetPassword)

	admin("GET /admin/videos", s.listVideos)
	admin("POST /admin/videos/{uuid}/retry", s.retryVideo)
	admin("POST /admin/videos/{uuid}/delete", s.deleteVideo)

	configurator("GET /admin/settings", s.settingsPage)
	configurator("POST /admin/settings", s.saveSettings)
}

func (s *Service) settingsPage(w http.ResponseWriter, r *http.Request, _ *web.User) error {
	return s.env.Render(w, r, http.StatusOK, "admin/settings.html", nil)
}

func (s *Service) saveSettings(w http.ResponseWriter, r *http.Request, user *web.User) error {
	if err := s.env.ParseForm(w, r); err != nil {
		return err
	}
	title := strings.TrimSpace(r.PostFormValue("site_title"))
	if title == "" || utf8.RuneCountInString(title) > 120 {
		return web.BadRequest("Invalid site title")
	}
	_, err := s.env.DB.ExecContext(r.Context(),
		"UPDATE config SET site_title = ?, updated_at = ? WHERE id = 1", title, db.Now())
	if err != nil {
		return err
	}
	s.env.Audit(r, user.ID, "settings_changed", "config", title)
	web.Redirect(w, "/admin/settings?success=1")
	return nil
}

// collect runs a query and scans every row.
func collect[T any](ctx context.Context, q db.Querier, scan func(*sql.Rows, *T) error, query string, args ...any) ([]T, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var v T
		if err := scan(rows, &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
