package auth

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/OMG-Software/Atomiser/internal/web"
)

// json adapts a handler so that its errors reach the script that called it as
// {"success": false, "error": ...} rather than as an HTML page.
func (s *Service) json(h web.HandlerFunc) web.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		err := h(w, r)
		if err == nil {
			return nil
		}
		var he *web.HTTPError
		var tooBig *http.MaxBytesError
		switch {
		case errors.As(err, &he):
		case errors.As(err, &tooBig):
			he = &web.HTTPError{Status: http.StatusRequestEntityTooLarge, Detail: "Request too large"}
		default:
			s.env.Log.Error("request failed", "method", r.Method, "path", r.URL.Path, "error", err)
			he = &web.HTTPError{Status: http.StatusInternalServerError, Detail: "Something went wrong. Please try again."}
		}
		return web.JSON(w, he.Status, map[string]any{"success": false, "error": he.Detail})
	}
}

func (s *Service) userJSON(h web.UserHandlerFunc) web.UserHandlerFunc {
	return func(w http.ResponseWriter, r *http.Request, user *web.User) error {
		return s.json(func(w http.ResponseWriter, r *http.Request) error { return h(w, r, user) })(w, r)
	}
}

// readJSON decodes a bounded JSON object into v once its "csrf" member checks out.
func readJSON(w http.ResponseWriter, r *http.Request, v any) error {
	web.LimitBody(w, r)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	var token struct{ CSRF string }
	if json.Unmarshal(body, &token) != nil {
		return web.BadRequest("Invalid JSON")
	}
	if err := web.CheckCSRF(r, token.CSRF); err != nil {
		return err
	}
	if json.Unmarshal(body, v) != nil {
		return web.BadRequest("Invalid request")
	}
	return nil
}

func writeSuccess(w http.ResponseWriter) error {
	return web.JSON(w, http.StatusOK, map[string]bool{"success": true})
}
