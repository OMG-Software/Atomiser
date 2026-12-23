package admin

import (
	"database/sql"
	"errors"
	"net/http"

	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/jobs"
	"github.com/OMG-Software/Atomiser/internal/roles"
	"github.com/OMG-Software/Atomiser/internal/web"
)

type listedVideo struct {
	UUID, Title, Visibility, Status, Owner, JobError string
	CreatedAt                                        db.Time
	Bytes                                            int64
	// Incomplete means that some qualities failed, and that the original is still
	// there to try again.
	Incomplete bool
	// Retrying means that missing qualities are being made while the video stays
	// available.
	Retrying bool
}

func (s *Service) listVideos(w http.ResponseWriter, r *http.Request, _ *web.User) error {
	status := r.URL.Query().Get("status")
	videos, err := collect(r.Context(), s.env.DB, func(rows *sql.Rows, v *listedVideo) error {
		return rows.Scan(&v.UUID, &v.Title, &v.Visibility, &v.Status, &v.CreatedAt, &v.Owner, &v.Bytes, &v.JobError, &v.Incomplete, &v.Retrying)
	}, `
		SELECT v.uuid, v.title, v.visibility, v.status, v.created_at, u.email,
		       (CASE WHEN v.raw_path IS NOT NULL THEN COALESCE(v.raw_size_bytes, 0) ELSE 0 END)
		         + (SELECT COALESCE(SUM(r.size_bytes), 0) FROM video_renditions r WHERE r.video_id = v.id),
		       COALESCE((SELECT j.last_error FROM transcode_jobs j WHERE j.video_id = v.id ORDER BY j.id DESC LIMIT 1), ''),
		       v.status = 'ready' AND COALESCE(v.raw_path, '') != '' AND EXISTS (
		         SELECT 1 FROM video_renditions r WHERE r.video_id = v.id AND r.status = 'failed'
		           AND NOT EXISTS (SELECT 1 FROM video_renditions ok
		                           WHERE ok.video_id = v.id AND ok.label = r.label AND ok.status = 'ready')),
		       v.status = 'ready' AND EXISTS (
		         SELECT 1 FROM transcode_jobs j WHERE j.video_id = v.id AND j.status IN ('queued', 'running'))
		FROM videos v JOIN users u ON v.owner_id = u.id
		WHERE ?1 = '' OR v.status = ?1
		ORDER BY v.created_at DESC, v.id DESC`, status)
	if err != nil {
		return err
	}
	return s.env.Render(w, r, http.StatusOK, "admin/videos.html", web.Data{
		"Videos":   videos,
		"Status":   status,
		"Statuses": []string{"ready", "processing", "uploading", "failed"},
	})
}

func (s *Service) retryVideo(w http.ResponseWriter, r *http.Request, user *web.User) error {
	if err := s.env.ParseForm(w, r); err != nil {
		return err
	}
	uuid := r.PathValue("uuid")
	var id int64
	var status string
	var hasRaw bool
	err := s.env.DB.QueryRowContext(r.Context(),
		"SELECT id, status, COALESCE(raw_path, '') != '' FROM videos WHERE uuid = ?", uuid).Scan(&id, &status, &hasRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return web.NotFound("Video not found")
	}
	if err != nil {
		return err
	}
	if !hasRaw {
		return web.BadRequest("The original upload is no longer on disk, so this video cannot be reprocessed.")
	}
	queued, err := jobs.Retry(r.Context(), s.env.DB, id)
	if errors.Is(err, jobs.ErrNothingToRetry) {
		return web.BadRequest("Every quality of this video is ready, so there is nothing to retry.")
	}
	if err != nil {
		return err
	}
	if !queued {
		return web.BadRequest("This video is already queued for processing.")
	}
	s.env.Audit(r, user.ID, "transcode_retried", "video", uuid)
	if status == "ready" {
		web.Redirect(w, "/admin/videos") // it stays ready
		return nil
	}
	web.Redirect(w, "/admin/videos?status=uploading")
	return nil
}

func (s *Service) deleteVideo(w http.ResponseWriter, r *http.Request, user *web.User) error {
	if err := s.env.ParseForm(w, r); err != nil {
		return err
	}
	uuid := r.PathValue("uuid")
	var id int64
	var ownerRole string
	err := s.env.DB.QueryRowContext(r.Context(),
		"SELECT v.id, u.role FROM videos v JOIN users u ON v.owner_id = u.id WHERE v.uuid = ?", uuid).Scan(&id, &ownerRole)
	if errors.Is(err, sql.ErrNoRows) {
		return web.NotFound("Video not found")
	}
	if err != nil {
		return err
	}
	// Only a Configurator may delete a Configurator's video. That covers their
	// own, so there is no separate owner check.
	if roles.Has(ownerRole, roles.Configurator) {
		if err := user.Require(roles.Configurator); err != nil {
			return err
		}
	}
	if err := s.videos.Delete(r.Context(), id); err != nil {
		return err
	}
	s.env.Audit(r, user.ID, "video_deleted", "video", uuid)
	web.Redirect(w, "/admin/videos")
	return nil
}
