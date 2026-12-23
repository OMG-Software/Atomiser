// Package web is the HTTP foundation shared by every feature package: request
// handling, sessions, CSRF, template rendering, error pages and auditing.
package web

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"

	"github.com/OMG-Software/Atomiser/internal/config"
	"github.com/OMG-Software/Atomiser/internal/db"
)

// Env carries the dependencies every handler needs.
type Env struct {
	Cfg    *config.Config
	DB     *sql.DB
	Log    *slog.Logger
	render *renderer
}

// NewEnv parses the embedded templates and returns a ready Env.
func NewEnv(cfg *config.Config, conn *sql.DB, log *slog.Logger) (*Env, error) {
	r, err := newRenderer()
	if err != nil {
		return nil, err
	}
	return &Env{Cfg: cfg, DB: conn, Log: log, render: r}, nil
}

// SiteTitle returns the configured site title.
func (e *Env) SiteTitle(ctx context.Context) string { return db.SiteTitle(ctx, e.DB) }

// HTTPError is an error with a status and a message that is safe to show.
type HTTPError struct {
	Status int
	Detail string
}

func (e *HTTPError) Error() string { return e.Detail }

// Error returns an HTTPError. Detail is shown to the user.
func Error(status int, detail string) error { return &HTTPError{status, detail} }

// Shorthands for the common cases.
func NotFound(detail string) error   { return Error(http.StatusNotFound, detail) }
func Forbidden(detail string) error  { return Error(http.StatusForbidden, detail) }
func BadRequest(detail string) error { return Error(http.StatusBadRequest, detail) }

// HandlerFunc is a handler that reports failure by returning an error, which
// becomes an error page. It must not have written a response in that case.
type HandlerFunc func(w http.ResponseWriter, r *http.Request) error

// UserHandlerFunc is a HandlerFunc for a signed-in user.
type UserHandlerFunc func(w http.ResponseWriter, r *http.Request, user *User) error

// Handle adapts a public handler.
func (e *Env) Handle(h HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := h(w, r); err != nil {
			e.fail(w, r, err)
		}
	})
}

// User adapts a handler that requires a signed-in user. Everyone else is
// redirected to the login page.
func (e *Env) User(h UserHandlerFunc) http.Handler {
	return e.Handle(func(w http.ResponseWriter, r *http.Request) error {
		user, err := e.CurrentUser(r)
		if err != nil {
			return err
		}
		if user == nil {
			Redirect(w, "/auth/login?next="+SafeNext(r.URL.Path))
			return nil
		}
		return h(w, r.WithContext(context.WithValue(r.Context(), userKey, user)), user)
	})
}

// Role adapts a handler that requires at least the given role.
func (e *Env) Role(role string, h UserHandlerFunc) http.Handler {
	return e.User(func(w http.ResponseWriter, r *http.Request, user *User) error {
		if err := user.Require(role); err != nil {
			return err
		}
		return h(w, r, user)
	})
}

// fail renders the error page for err.
func (e *Env) fail(w http.ResponseWriter, r *http.Request, err error) {
	var he *HTTPError
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &he):
	case errors.As(err, &tooBig):
		he = &HTTPError{http.StatusRequestEntityTooLarge, "Request too large"}
	case r.Context().Err() != nil:
		return // the client has gone
	default:
		e.Log.Error("request failed", "method", r.Method, "path", r.URL.Path, "error", err)
		he = &HTTPError{http.StatusInternalServerError, "Something went wrong. Please try again."}
	}
	// A handler attaches the user to its own copy of the request, so look it up
	// here: the page has to show a signed-in visitor their usual navigation.
	if UserFrom(r.Context()) == nil {
		if user, err := e.CurrentUser(r); err == nil && user != nil {
			r = r.WithContext(context.WithValue(r.Context(), userKey, user))
		}
	}
	page := "errors/generic.html"
	switch he.Status {
	case http.StatusNotFound:
		page = "errors/404.html"
	case http.StatusForbidden:
		page = "errors/403.html"
	}
	if err := e.Render(w, r, he.Status, page, Data{"Detail": he.Detail, "Status": he.Status}); err != nil {
		e.Log.Error("rendering error page", "error", err)
		http.Error(w, he.Detail, he.Status)
	}
}

// Redirect sends a 303 to a local URL.
func Redirect(w http.ResponseWriter, location string) {
	w.Header().Set("Location", location)
	w.WriteHeader(http.StatusSeeOther)
}
