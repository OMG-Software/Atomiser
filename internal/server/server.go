// Package server wires the feature packages into one application.
package server

import (
	"database/sql"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/OMG-Software/Atomiser/internal/admin"
	"github.com/OMG-Software/Atomiser/internal/auth"
	"github.com/OMG-Software/Atomiser/internal/config"
	"github.com/OMG-Software/Atomiser/internal/invites"
	"github.com/OMG-Software/Atomiser/internal/jobs"
	"github.com/OMG-Software/Atomiser/internal/mail"
	"github.com/OMG-Software/Atomiser/internal/notify"
	"github.com/OMG-Software/Atomiser/internal/ratelimit"
	"github.com/OMG-Software/Atomiser/internal/users"
	"github.com/OMG-Software/Atomiser/internal/videos"
	"github.com/OMG-Software/Atomiser/internal/web"
)

// App is the assembled application.
type App struct {
	Handler http.Handler
	Videos  *videos.Service
	Notify  *notify.Service
	Jobs    *jobs.Pool
}

// New builds the application around an open, migrated database.
func New(cfg *config.Config, conn *sql.DB, log *slog.Logger) (*App, error) {
	env, err := web.NewEnv(cfg, conn, log)
	if err != nil {
		return nil, err
	}
	mailer := mail.New(cfg, log)
	limiter := ratelimit.New(cfg, conn, log)
	notifier := notify.New(env, mailer)
	video := videos.New(env, notifier)
	authn := auth.New(env, mailer, notifier, limiter)

	mux := http.NewServeMux()
	authn.Register(mux)
	users.New(env, mailer, notifier).Register(mux)
	invites.New(env, mailer).Register(mux)
	admin.New(env, mailer, video, limiter).Register(mux)
	notifier.Register(mux)
	video.Register(mux)
	static := web.StaticHandler()
	mux.Handle("GET /static/", static)
	// Browsers ask for this on responses that have no <link rel="icon">.
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		r.URL.Path = "/static/img/icon.ico"
		static.ServeHTTP(w, r)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		_ = web.JSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.Handle("/", env.Handle(func(w http.ResponseWriter, r *http.Request) error {
		if target := withoutSlash(mux, r); target != "" {
			http.Redirect(w, r, target, http.StatusTemporaryRedirect)
			return nil
		}
		return web.NotFound("Not Found")
	}))

	return &App{
		Handler: env.Middleware(mux),
		Videos:  video,
		Notify:  notifier,
		Jobs: jobs.NewPool(cfg, conn, log, jobs.Hooks{
			Transcode: video.Transcode, PurgeOriginal: video.PurgeOriginal, Ready: notifier.QueueNewVideo,
		}),
	}, nil
}

// withoutSlash returns the address of the page that r.URL would name without its
// trailing slash, or "" if there is none. The Python version redirected these, so
// they may be bookmarked. Only the address of a registered page is returned, which
// keeps a path like /\evil.example/ from becoming a redirect to another site.
func withoutSlash(mux *http.ServeMux, r *http.Request) string {
	path := strings.TrimRight(r.URL.Path, "/")
	if (r.Method != http.MethodGet && r.Method != http.MethodHead) || path == "" || path == r.URL.Path {
		return ""
	}
	page := r.Clone(r.Context())
	page.URL.Path, page.URL.RawPath = path, ""
	if _, pattern := mux.Handler(page); strings.HasSuffix(pattern, "/") {
		return ""
	}
	return web.SafeNext((&url.URL{Path: path, RawQuery: r.URL.RawQuery}).String())
}
