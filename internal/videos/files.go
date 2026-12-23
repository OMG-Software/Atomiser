package videos

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// Delete removes a video's files and then its row. Every code path that deletes
// a video must use it: deleting only the row leaks the media forever. It checks
// no permissions, and deleting a video that does not exist is not an error.
//
// It ignores cancellation: stopping halfway would leave a video without files.
func (s *Service) Delete(ctx context.Context, videoID int64) error {
	ctx = context.WithoutCancel(ctx)
	var uuid string
	var raw, thumb sql.NullString
	err := s.env.DB.QueryRowContext(ctx, "SELECT uuid, raw_path, thumbnail_path FROM videos WHERE id = ?", videoID).
		Scan(&uuid, &raw, &thumb)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	dir, err := s.videoDir(uuid)
	if err != nil {
		return err
	}
	paths, err := s.renditionPaths(ctx, videoID)
	if err != nil {
		return err
	}
	for _, path := range append(paths, raw.String, thumb.String) {
		if err := s.removeUpload(path); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if _, err := s.env.DB.ExecContext(ctx, "DELETE FROM videos WHERE id = ?", videoID); err != nil {
		return err
	}
	// A transcode that was starting up may have recreated the directory before
	// the row went.
	return os.RemoveAll(dir)
}

func (s *Service) renditionPaths(ctx context.Context, videoID int64) ([]string, error) {
	rows, err := s.env.DB.QueryContext(ctx, "SELECT file_path FROM video_renditions WHERE video_id = ?", videoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var paths []string
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	return paths, rows.Err()
}

// videoDir is the directory holding a video's renditions and thumbnail.
func (s *Service) videoDir(uuid string) (string, error) {
	if uuid == "" || uuid == "." || uuid == ".." || filepath.Base(uuid) != uuid {
		// Anything else would name, and Delete would remove, some other directory.
		return "", fmt.Errorf("invalid video uuid %q", uuid)
	}
	return filepath.Join(s.env.Cfg.VideosDir(), uuid), nil
}

// removeUpload deletes one file. A file that is already gone is fine, and one
// outside the upload directory is not ours to delete.
func (s *Service) removeUpload(path string) error {
	if path == "" {
		return nil
	}
	// Resolve the parent only: if path itself is a link, the link is removed.
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := s.relativeToUploads(filepath.Join(parent, filepath.Base(path))); err != nil {
		s.env.Log.Warn("not deleting a file outside the upload directory", "path", path)
		return nil
	}
	if err := os.Remove(path); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// locate resolves a stored path and returns the real file together with its
// path relative to the upload directory.
func (s *Service) locate(path string) (full, relative string, err error) {
	if full, err = filepath.EvalSymlinks(path); err != nil {
		return "", "", err
	}
	relative, err = s.relativeToUploads(full)
	return full, relative, err
}

// relativeToUploads fails unless the already resolved path is inside the
// upload directory.
func (s *Service) relativeToUploads(resolved string) (string, error) {
	root, err := filepath.EvalSymlinks(s.env.Cfg.UploadDir)
	if err != nil {
		return "", err
	}
	relative, err := filepath.Rel(root, resolved)
	if err != nil {
		return "", err
	}
	if relative == "." || !filepath.IsLocal(relative) {
		return "", fmt.Errorf("%s is outside the upload directory", resolved)
	}
	return relative, nil
}
