package videos

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"path/filepath"
	"strconv"

	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/web"
)

const (
	perPage = 12
	maxPage = 1_000_000 // keeps the offset arithmetic far from overflow
)

// listed is a video together with what the pages show about it.
type listed struct {
	UUID         string
	Title        string
	HasThumbnail bool
	Duration     int64
	CreatedAt    db.Time
	OwnerID      int64
	OwnerName    string
}

// ownerName is the public name of the video's owner. Accounts without a display
// name must not have their email address shown to other members instead.
const ownerName = "COALESCE(NULLIF(u.display_name, ''), 'Member')"

func (s *Service) feed(w http.ResponseWriter, r *http.Request, _ *web.User) error {
	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 1 || page > maxPage {
		page = 1
	}
	// One extra row tells whether there is a next page.
	rows, err := s.env.DB.QueryContext(r.Context(), `
		SELECT v.uuid, v.title, COALESCE(v.thumbnail_path, '') <> '', COALESCE(v.duration_seconds, 0),
		       v.created_at, u.id, `+ownerName+`
		FROM videos v JOIN users u ON v.owner_id = u.id
		WHERE v.visibility = 'site' AND v.status = 'ready'
		ORDER BY v.created_at DESC, v.id DESC
		LIMIT ? OFFSET ?`, perPage+1, (page-1)*perPage)
	if err != nil {
		return err
	}
	defer rows.Close()
	var videos []listed
	for rows.Next() {
		var v listed
		err := rows.Scan(&v.UUID, &v.Title, &v.HasThumbnail, &v.Duration, &v.CreatedAt, &v.OwnerID, &v.OwnerName)
		if err != nil {
			return err
		}
		videos = append(videos, v)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	hasNext := len(videos) > perPage
	return s.env.Render(w, r, http.StatusOK, "videos/feed.html", web.Data{
		"Videos": videos[:min(len(videos), perPage)], "Page": page, "HasNext": hasNext,
	})
}

func (s *Service) player(w http.ResponseWriter, r *http.Request, user *web.User) error {
	v, err := s.find(r.Context(), r.PathValue("uuid"))
	if err != nil {
		return err
	}
	if err := v.checkVisible(user); err != nil {
		return err
	}
	info := listed{UUID: v.UUID, Title: v.Title, HasThumbnail: v.Thumbnail != "", OwnerID: v.OwnerID}
	err = s.env.DB.QueryRowContext(r.Context(), `
		SELECT COALESCE(v.duration_seconds, 0), v.created_at, `+ownerName+`
		FROM videos v JOIN users u ON v.owner_id = u.id WHERE v.id = ?`, v.ID).
		Scan(&info.Duration, &info.CreatedAt, &info.OwnerName)
	if err != nil {
		return err
	}
	playable, err := s.playable(r.Context(), v)
	if err != nil {
		return err
	}
	progress, err := s.progress(r.Context(), v.ID)
	if err != nil {
		return err
	}
	return s.env.Render(w, r, http.StatusOK, "videos/player.html", web.Data{
		"Video": info, "Description": v.Description, "Visibility": v.Visibility, "Status": v.Status,
		"Renditions": playable, "Progress": progress,
		"IsOwner": user.ID == v.OwnerID, "IsAdmin": user.IsAdmin(),
	})
}

type playableRendition struct {
	Label    string
	Filename string
	Size     int64
	path     string
}

// playable lists the qualities that can be watched, best first.
func (s *Service) playable(ctx context.Context, v *video) ([]playableRendition, error) {
	if v.Status != "ready" {
		return nil, nil // the stream refuses until all of them are done
	}
	// Rows written before the Go port have no height, so fall back to the
	// number in the label ("720p").
	rows, err := s.env.DB.QueryContext(ctx, `
		SELECT label, file_path, COALESCE(size_bytes, 0) FROM video_renditions
		WHERE video_id = ? AND status = 'ready'
		ORDER BY COALESCE(height, CAST(label AS INTEGER)) DESC, id DESC`, v.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []playableRendition
	seen := map[string]bool{}
	for rows.Next() {
		var p playableRendition
		if err := rows.Scan(&p.Label, &p.path, &p.Size); err != nil {
			return nil, err
		}
		p.Filename = filepath.Base(p.path)
		// Older releases left one row per attempt for the same file.
		if !seen[p.Filename] {
			seen[p.Filename] = true
			list = append(list, p)
		}
	}
	return list, rows.Err()
}

type progress struct {
	Total, Ready, Percent int
	Attempts              int
	LastError             string
}

// progress counts finished renditions and describes the latest job.
func (s *Service) progress(ctx context.Context, videoID int64) (progress, error) {
	var p progress
	err := s.env.DB.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(SUM(status = 'ready'), 0) FROM video_renditions WHERE video_id = ?`, videoID).
		Scan(&p.Total, &p.Ready)
	if err != nil {
		return p, err
	}
	// Before the rows exist there is nothing to measure, and the page shows an
	// indeterminate bar.
	if p.Total > 0 {
		p.Percent = p.Ready * 100 / p.Total
	}
	var lastError sql.NullString
	err = s.env.DB.QueryRowContext(ctx,
		"SELECT attempts, last_error FROM transcode_jobs WHERE video_id = ? ORDER BY id DESC LIMIT 1", videoID).
		Scan(&p.Attempts, &lastError)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	p.LastError = lastError.String
	return p, err
}

// status is polled by the player page while a video is being processed.
func (s *Service) status(w http.ResponseWriter, r *http.Request, user *web.User) error {
	v, err := s.find(r.Context(), r.PathValue("uuid"))
	if err != nil {
		return err
	}
	if err := v.checkVisible(user); err != nil {
		return err
	}
	p, err := s.progress(r.Context(), v.ID)
	if err != nil {
		return err
	}
	return web.JSON(w, http.StatusOK, map[string]any{
		"status":           v.Status,
		"ready":            v.Status == "ready",
		"renditions_ready": p.Ready,
		"renditions_total": p.Total,
		"percent":          p.Percent,
	})
}
