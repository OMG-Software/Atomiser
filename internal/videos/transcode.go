package videos

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/jobs"
	"github.com/OMG-Software/Atomiser/internal/security"
)

var errVideoGone = errors.New("the video was deleted")

// shutdownGrace covers the time between a service manager signalling every
// process of the site and this one cancelling its workers, which it does only
// after finishing open requests.
const shutdownGrace = 15 * time.Second

// Transcode implements jobs.Hooks.
//
// An attempt writes to a directory of its own and moves each finished file into
// place inside t.Commit, so a worker that has lost the job can neither overwrite
// nor remove what the new owner has made.
func (s *Service) Transcode(ctx context.Context, t jobs.Task) error {
	dir, err := s.videoDir(t.UUID)
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, ".tmp-"+security.Token(9))
	defer os.RemoveAll(tmp)
	if err := s.transcode(ctx, t, dir, tmp); err != nil {
		s.removeIfDeleted(context.WithoutCancel(ctx), t.VideoID, dir)
		return err
	}
	return nil
}

// removeIfDeleted cleans up output written after the video was deleted.
func (s *Service) removeIfDeleted(ctx context.Context, videoID int64, dir string) {
	err := s.env.DB.QueryRowContext(ctx, "SELECT id FROM videos WHERE id = ?", videoID).Scan(&videoID)
	if !errors.Is(err, sql.ErrNoRows) {
		return
	}
	if err := os.RemoveAll(dir); err != nil {
		s.env.Log.Error("removing the files of a deleted video", "path", dir, "error", err)
	}
}

func (s *Service) transcode(ctx context.Context, t jobs.Task, dir, tmp string) error {
	// Starts from nothing: what earlier attempts left would only take up space.
	// This also tells the player page that real work has begun.
	err := t.Commit(ctx, func(tx *sql.Tx) error {
		err := updateVideo(ctx, tx, "UPDATE videos SET status = 'processing', thumbnail_path = NULL WHERE id = ?", t.VideoID)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM video_renditions WHERE video_id = ?", t.VideoID); err != nil {
			return err
		}
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		return os.MkdirAll(tmp, 0o755)
	})
	if err != nil {
		return err
	}
	info, err := probe(ctx, t.RawPath, filepath.Ext(t.RawPath))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.env.Log.Warn("probing a video failed", "video", t.VideoID, "error", err)
	}
	if err := s.makeThumbnail(ctx, t, dir, tmp, info.duration); err != nil {
		return err
	}
	if !s.env.Cfg.TranscodeVideo {
		return serveOriginal(ctx, t, info)
	}

	rows, err := startRenditions(ctx, t, dir, renditionsFor(info.displayHeight))
	if err != nil {
		return err
	}
	var lastErr error
	failed := 0
	// One at a time keeps the load predictable.
	for _, r := range rows {
		draft := filepath.Join(tmp, filepath.Base(r.path))
		var size int64
		err := transcodeTo(ctx, t.RawPath, draft, r.rendition)
		if err == nil {
			size, err = finished(draft)
		}
		if err == nil {
			err = t.Commit(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx,
					"UPDATE video_renditions SET status = 'ready', size_bytes = ? WHERE id = ?", size, r.id); err != nil {
					return err
				}
				return os.Rename(draft, r.path)
			})
			if err != nil {
				return err
			}
			continue
		}
		if err := interrupted(ctx, err); err != nil {
			return err
		}
		s.env.Log.Warn("rendition failed", "video", t.VideoID, "label", r.label, "error", err)
		lastErr = err
		failed++
		_ = os.Remove(draft) // makes room for the next one; it may not exist
		err = t.Commit(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, "UPDATE video_renditions SET status = 'failed', size_bytes = 0 WHERE id = ?", r.id)
			return err
		})
		if err != nil {
			return err
		}
	}
	switch {
	case failed == len(rows):
		return fmt.Errorf("transcode produced no usable renditions: %w", lastErr)
	case failed > 0 && !t.LastAttempt:
		// Often temporary, such as a full disk.
		return fmt.Errorf("%d of %d qualities failed: %w", failed, len(rows), lastErr)
	case failed > 0:
		s.env.Log.Error("publishing a video without all of its qualities; the original is kept so that it can be retried",
			"video", t.VideoID, "failed", failed, "error", lastErr)
	}
	if err := syncPath(dir); err != nil {
		return err
	}
	return t.Commit(ctx, func(tx *sql.Tx) error { return markReady(ctx, tx, t.VideoID, info) })
}

// interrupted returns an error if err means the work was stopped rather than
// that the file is bad. A service manager may signal ffmpeg before this process
// learns of the shutdown; carrying on would publish the video with qualities
// missing, so wait to see whether a shutdown follows.
func interrupted(ctx context.Context, err error) error {
	if killedBySignal(err) {
		select {
		case <-ctx.Done():
		case <-time.After(shutdownGrace):
			return err
		}
	}
	return ctx.Err()
}

// makeThumbnail extracts a frame from the middle of the video. A video without
// one is still playable, so only cancellation and database errors are returned.
func (s *Service) makeThumbnail(ctx context.Context, t jobs.Task, dir, tmp string, duration float64) error {
	middle := duration / 2
	if duration == 0 {
		middle = 1
	}
	draft, path := filepath.Join(tmp, "poster.jpg"), filepath.Join(dir, "poster.jpg")
	// Seeking past the end yields no frame and no error, so fall back to the
	// first frame when the duration is unknown or wrong.
	for _, at := range []float64{middle, 0} {
		err := extractThumbnail(ctx, t.RawPath, draft, at)
		if err == nil {
			_, err = finished(draft)
		}
		if err == nil {
			return t.Commit(ctx, func(tx *sql.Tx) error {
				if err := updateVideo(ctx, tx, "UPDATE videos SET thumbnail_path = ? WHERE id = ?", path, t.VideoID); err != nil {
					return err
				}
				return os.Rename(draft, path)
			})
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.env.Log.Warn("thumbnail failed", "video", t.VideoID, "at", at, "error", err)
	}
	return nil
}

type renditionRow struct {
	rendition
	id   int64
	path string
}

// startRenditions stores a pending row for every quality.
func startRenditions(ctx context.Context, t jobs.Task, dir string, specs []rendition) ([]renditionRow, error) {
	var rows []renditionRow
	err := t.Commit(ctx, func(tx *sql.Tx) error {
		for _, spec := range specs {
			path := filepath.Join(dir, spec.label+".mp4")
			res, err := tx.ExecContext(ctx, `
				INSERT INTO video_renditions (video_id, label, height, file_path, status)
				VALUES (?, ?, ?, ?, 'pending')`, t.VideoID, spec.label, spec.height, path)
			if err != nil {
				return err
			}
			id, err := res.LastInsertId()
			if err != nil {
				return err
			}
			rows = append(rows, renditionRow{spec, id, path})
		}
		return nil
	})
	return rows, err
}

// serveOriginal publishes the upload itself as the only rendition.
func serveOriginal(ctx context.Context, t jobs.Task, info mediaInfo) error {
	size, err := finished(t.RawPath)
	if err != nil {
		return err
	}
	label := "original"
	if info.displayHeight > 0 {
		label = fmt.Sprintf("%dp", info.displayHeight)
	}
	return t.Commit(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO video_renditions (video_id, label, height, file_path, status, size_bytes)
			VALUES (?, ?, ?, ?, 'ready', ?)`,
			t.VideoID, label, sql.NullInt64{Int64: int64(info.displayHeight), Valid: info.displayHeight > 0}, t.RawPath, size)
		if err != nil {
			return err
		}
		return markReady(ctx, tx, t.VideoID, info)
	})
}

func markReady(ctx context.Context, tx *sql.Tx, videoID int64, info mediaInfo) error {
	return updateVideo(ctx, tx, "UPDATE videos SET status = 'ready', duration_seconds = ? WHERE id = ?",
		int64(info.duration), videoID)
}

// updateVideo runs an update that must hit a row. If it does not, the video has
// been deleted meanwhile.
func updateVideo(ctx context.Context, q db.Querier, query string, args ...any) error {
	res, err := q.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	return errVideoGone
}

// PurgeOriginal deletes the upload of a ready video. It is roughly the size of all
// renditions combined and is never served. It stays if it is the only copy of
// something: when a rendition failed, or when it is itself the rendition.
func (s *Service) PurgeOriginal(ctx context.Context, videoID int64) {
	if s.env.Cfg.KeepRawUploads {
		return
	}
	// One transaction, so that nobody can queue the video again in between.
	err := db.InTx(ctx, s.env.DB, func(tx *sql.Tx) error {
		var raw string
		err := tx.QueryRowContext(ctx, `
			SELECT raw_path FROM videos v
			WHERE id = ? AND status = 'ready' AND raw_path != ''
			  AND EXISTS (SELECT 1 FROM video_renditions r WHERE r.video_id = v.id)
			  AND NOT EXISTS (SELECT 1 FROM video_renditions r
			                  WHERE r.video_id = v.id AND (r.status != 'ready' OR r.file_path = v.raw_path))`, videoID).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := s.removeUpload(raw); err != nil {
			return err
		}
		if _, err := os.Lstat(raw); err == nil {
			return fmt.Errorf("%s was not deleted", raw) // it is outside the upload directory
		}
		_, err = tx.ExecContext(ctx, "UPDATE videos SET raw_path = NULL WHERE id = ?", videoID)
		return err
	})
	if err != nil {
		s.env.Log.Warn("could not purge an original upload", "video", videoID, "error", err)
	}
}

// finished checks that a file has content and returns its size. It waits until
// the file is safely on the disk, because the original is deleted afterwards.
func finished(path string) (int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	if info.Size() == 0 {
		return 0, fmt.Errorf("%s is empty", path)
	}
	return info.Size(), syncPath(path)
}

// syncPath flushes a file, or the names in a directory, to the disk.
func syncPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
