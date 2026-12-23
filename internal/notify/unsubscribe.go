package notify

import (
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/OMG-Software/Atomiser/internal/web"
)

// The unsubscribe routes authenticate with the secret token from the emailed
// link, not a session, so they work straight from a mail client. That is also
// why the POST has no CSRF check: there is no ambient authority to abuse, and
// requiring a token would break one-click unsubscribe.

type subscriber struct {
	id         int64
	Email      string
	Subscribed bool
}

// byToken returns nil if no user holds the token.
func (s *Service) byToken(r *http.Request, token string) (*subscriber, error) {
	if token == "" {
		return nil, nil
	}
	var sub subscriber
	err := s.env.DB.QueryRowContext(r.Context(),
		"SELECT id, email, notify_new_videos FROM users WHERE notify_token = ?", token).
		Scan(&sub.id, &sub.Email, &sub.Subscribed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &sub, nil
}

// unsubscribePage only asks for confirmation. Mail scanners and link
// prefetchers follow URLs in email, so a GET that changed anything would
// unsubscribe people who never clicked.
func (s *Service) unsubscribePage(w http.ResponseWriter, r *http.Request) error {
	token := strings.TrimSpace(r.URL.Query().Get("token"))
	sub, err := s.byToken(r, token)
	if err != nil {
		return err
	}
	status := http.StatusOK
	if sub == nil {
		status = http.StatusNotFound
	}
	return s.renderUnsubscribe(w, r, status, token, sub, false)
}

func (s *Service) unsubscribe(w http.ResponseWriter, r *http.Request) error {
	web.LimitBody(w, r)
	parse := r.ParseForm
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") { // allowed by RFC 8058
		parse = func() error { return r.ParseMultipartForm(1 << 20) }
	}
	if err := parse(); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return err
		}
		return web.BadRequest("Malformed form data")
	}
	token := strings.TrimSpace(r.PostFormValue("token"))
	if token == "" {
		// One-click clients post to the List-Unsubscribe URL as it stands.
		token = strings.TrimSpace(r.URL.Query().Get("token"))
	}
	sub, err := s.byToken(r, token)
	if err != nil {
		return err
	}
	if sub == nil {
		return web.NotFound("Unknown unsubscribe link")
	}
	sub.Subscribed = r.PostFormValue("resubscribe") != ""
	if err := s.SetPreference(r.Context(), sub.id, sub.Subscribed); err != nil {
		return err
	}
	s.env.Log.Info("notification preference changed by email link", "user", sub.id, "subscribed", sub.Subscribed)
	return s.renderUnsubscribe(w, r, http.StatusOK, token, sub, true)
}

func (s *Service) renderUnsubscribe(w http.ResponseWriter, r *http.Request, status int, token string, sub *subscriber, done bool) error {
	return s.env.Render(w, r, status, "notifications/unsubscribe.html",
		web.Data{"Token": token, "Target": sub, "Done": done})
}
