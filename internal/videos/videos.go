// Package videos handles upload, transcoding, the feed, the player, streaming
// and file cleanup.
package videos

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/OMG-Software/Atomiser/internal/notify"
	"github.com/OMG-Software/Atomiser/internal/roles"
	"github.com/OMG-Software/Atomiser/internal/web"
)

// Service serves videos.
type Service struct {
	env     *web.Env
	notify  *notify.Service
	uploads keyedLock
}

// New returns a Service.
func New(env *web.Env, n *notify.Service) *Service { return &Service{env: env, notify: n} }

// Register adds the routes.
func (s *Service) Register(mux *http.ServeMux) {
	mux.Handle("GET /{$}", s.env.User(s.feed))
	mux.Handle("GET /videos/{uuid}", s.env.User(s.player))
	mux.Handle("GET /videos/{uuid}/status", s.env.User(s.status))
	mux.Handle("POST /videos/{uuid}/edit", s.env.User(s.edit))
	mux.Handle("POST /videos/{uuid}/delete", s.env.User(s.delete))
	mux.Handle("GET /upload", s.env.User(s.uploadPage))
	mux.Handle("POST /upload", s.env.User(s.upload))
	mux.Handle("POST /upload/chunk", s.env.User(s.uploadChunk))
	mux.Handle("POST /upload/complete", s.env.User(s.uploadComplete))
	mux.Handle("GET /stream/{uuid}/{filename}", s.env.User(s.stream))
	mux.Handle("GET /thumb/{uuid}", s.env.User(s.thumbnail))
}

// video is a stored video as the handlers need it.
type video struct {
	ID          int64
	UUID        string
	OwnerID     int64
	Title       string
	Description string
	Visibility  string
	Status      string
	Thumbnail   string
}

// find loads a video by uuid, or returns a 404.
func (s *Service) find(ctx context.Context, uuid string) (*video, error) {
	var v video
	var description, thumbnail sql.NullString
	err := s.env.DB.QueryRowContext(ctx, `
		SELECT id, uuid, owner_id, title, description, visibility, status, thumbnail_path
		FROM videos WHERE uuid = ?`, uuid).
		Scan(&v.ID, &v.UUID, &v.OwnerID, &v.Title, &description, &v.Visibility, &v.Status, &thumbnail)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, web.NotFound("Video not found")
	}
	v.Description, v.Thumbnail = description.String, thumbnail.String
	return &v, err
}

func (v *video) managedBy(user *web.User) bool { return user.ID == v.OwnerID || user.IsAdmin() }

// checkVisible returns a 403 unless the user may watch the video.
func (v *video) checkVisible(user *web.User) error {
	if v.Visibility == "private" && !v.managedBy(user) {
		return web.Forbidden("Private video")
	}
	return nil
}

// details are the fields a person enters about a video.
type details struct{ title, description string }

// cleanDetails trims and validates a title and description.
func cleanDetails(title, description string) (details, error) {
	// Forms submit line breaks as CRLF, but maxlength counts them as one.
	d := details{strings.TrimSpace(title), strings.TrimSpace(strings.ReplaceAll(description, "\r\n", "\n"))}
	switch {
	case d.title == "":
		return d, web.BadRequest("Please give your video a title.")
	case utf8.RuneCountInString(d.title) > 200:
		return d, web.BadRequest("The title is too long. Please keep it to 200 characters.")
	case utf8.RuneCountInString(d.description) > 5000:
		return d, web.BadRequest("The description is too long. Please keep it to 5000 characters.")
	}
	return d, nil
}

func (s *Service) edit(w http.ResponseWriter, r *http.Request, user *web.User) error {
	if err := s.env.ParseForm(w, r); err != nil {
		return err
	}
	d, err := cleanDetails(r.PostFormValue("title"), r.PostFormValue("description"))
	if err != nil {
		return err
	}
	v, err := s.find(r.Context(), r.PathValue("uuid"))
	if err != nil {
		return err
	}
	if !v.managedBy(user) {
		return web.Forbidden("You cannot edit this video")
	}
	// Visibility is optional, so that leaving it out cannot silently make a
	// private video public.
	visibility := v.Visibility
	if r.PostForm.Has("visibility") {
		visibility = r.PostForm.Get("visibility")
		if visibility != "site" && visibility != "private" {
			return web.BadRequest("Invalid visibility")
		}
	}
	_, err = s.env.DB.ExecContext(r.Context(),
		"UPDATE videos SET title = ?, description = ?, visibility = ? WHERE id = ?",
		d.title, d.description, visibility, v.ID)
	if err != nil {
		return err
	}
	if visibility != v.Visibility {
		s.env.Audit(r, user.ID, "video_visibility_changed", "video", v.UUID)
		if visibility == "site" {
			// Announces the video unless it is unfinished or was announced before.
			if _, err := s.notify.QueueNewVideo(context.WithoutCancel(r.Context()), v.ID); err != nil {
				s.env.Log.Error("queueing new-video notifications", "video", v.ID, "error", err)
			}
		}
	}
	web.Redirect(w, "/videos/"+v.UUID+"?success=1")
	return nil
}

func (s *Service) delete(w http.ResponseWriter, r *http.Request, user *web.User) error {
	if err := s.env.ParseForm(w, r); err != nil {
		return err
	}
	v, err := s.find(r.Context(), r.PathValue("uuid"))
	if err != nil {
		return err
	}
	if !v.managedBy(user) {
		return web.Forbidden("You cannot delete this video")
	}
	destination := "/profile"
	if user.ID != v.OwnerID {
		destination = "/admin/videos"
		// Only a Configurator may delete a Configurator's video.
		var ownerRole string
		err := s.env.DB.QueryRowContext(r.Context(), "SELECT role FROM users WHERE id = ?", v.OwnerID).Scan(&ownerRole)
		if err != nil {
			return err
		}
		if ownerRole == roles.Configurator {
			if err := user.Require(roles.Configurator); err != nil {
				return err
			}
		}
	}
	// Finish even if the browser goes away, rather than leave half a video.
	if err := s.Delete(r.Context(), v.ID); err != nil {
		return err
	}
	s.env.Audit(r, user.ID, "video_deleted", "video", v.UUID)
	web.Redirect(w, destination)
	return nil
}
