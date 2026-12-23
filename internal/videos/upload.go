package videos

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"

	"github.com/google/uuid"

	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/jobs"
	"github.com/OMG-Software/Atomiser/internal/web"
)

const (
	// formOverhead is allowed on top of the file for boundaries and text fields.
	formOverhead = 1 << 20
	maxFields    = 32
	maxFieldLen  = 64 << 10
	maxHeight    = 1080
)

var (
	errTooLarge    = web.Error(http.StatusRequestEntityTooLarge, "Upload too large")
	errUnsupported = web.BadRequest("Unsupported video format")
	errNoFile      = web.BadRequest("Please choose a video file to upload.")
	errBrokenOff   = web.BadRequest("The upload was interrupted. Please try again.")
)

func (s *Service) uploadPage(w http.ResponseWriter, r *http.Request, _ *web.User) error {
	return s.env.Render(w, r, http.StatusOK, "videos/upload.html", web.Data{"MaxUploadMB": s.env.Cfg.MaxUploadMB})
}

// upload takes a whole file in one request. The upload page uses the chunked
// routes instead when JavaScript is available.
func (s *Service) upload(w http.ResponseWriter, r *http.Request, user *web.User) error {
	defer drain(r)
	limit := s.env.Cfg.MaxUploadBytes()
	fields, file, err := s.readForm(w, r, "video", limit)
	if err != nil {
		return err
	}
	d, err := cleanDetails(fields["title"], fields["description"])
	if err != nil {
		return err
	}
	if r.ContentLength > limit+formOverhead {
		return errTooLarge
	}

	// Received in the staging directory, so that a file left behind by a crash
	// is cleaned up like any other abandoned upload.
	s.sweepStaging("")
	path := filepath.Join(s.env.Cfg.StagingDir(), uuid.NewString()+".part")
	defer os.Remove(path) // it has been moved away by then if all went well
	size, err := receive(path, file, limit)
	if err != nil {
		return err
	}
	id, err := s.ingest(r.Context(), path, size, user.ID, d, visibilityOrSite(fields["visibility"]))
	if err != nil {
		return err
	}
	web.Redirect(w, "/videos/"+id)
	return nil
}

func visibilityOrSite(v string) string {
	if v == "private" {
		return v
	}
	return "site"
}

// receive streams a file part to a new file.
func receive(path string, part io.Reader, limit int64) (int64, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	size, err := io.Copy(f, bodyReader{io.LimitReader(part, limit+1)})
	if err != nil {
		return 0, err
	}
	if size > limit {
		return 0, errTooLarge
	}
	return size, f.Close()
}

// readForm reads the text fields of a multipart form up to its file, whose
// content the caller then streams. The body is limited to a file of maxFile
// bytes. No file content is accepted before a valid CSRF token has been seen,
// so the csrf field, like every other one, has to come first.
func (s *Service) readForm(w http.ResponseWriter, r *http.Request, fileField string, maxFile int64) (map[string]string, io.Reader, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxFile+formOverhead)
	mr, err := r.MultipartReader()
	if err != nil {
		if err := s.env.ParseForm(w, r); err != nil {
			return nil, nil, err
		}
		return nil, nil, errNoFile
	}
	fields := map[string]string{}
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			if err := web.CheckCSRF(r, fields["csrf"]); err != nil {
				return nil, nil, err
			}
			return nil, nil, errNoFile
		}
		if err != nil {
			return nil, nil, bodyError(err)
		}
		if part.FormName() == fileField {
			if err := web.CheckCSRF(r, fields["csrf"]); err != nil {
				return nil, nil, err
			}
			if part.FileName() == "" {
				return nil, nil, errNoFile // what a browser sends when none was picked
			}
			return fields, part, nil
		}
		value, err := readField(part)
		if err != nil {
			return nil, nil, err
		}
		fields[part.FormName()] = value
		if len(fields) > maxFields {
			return nil, nil, web.BadRequest("Malformed form data")
		}
	}
}

// drain discards the rest of the body, which readForm has limited. A browser
// that is still sending when the connection closes reports a network error
// instead of showing the response.
func drain(r *http.Request) { _, _ = io.Copy(io.Discard, r.Body) }

func readField(part *multipart.Part) (string, error) {
	value, err := io.ReadAll(io.LimitReader(part, maxFieldLen+1))
	if err != nil {
		return "", bodyError(err)
	}
	if len(value) > maxFieldLen {
		return "", web.BadRequest("Malformed form data")
	}
	return string(value), nil
}

// bodyError turns a failure to read the request into the response for it.
func bodyError(err error) error {
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		return errTooLarge
	}
	return errBrokenOff
}

// bodyReader applies bodyError, so that copying to disk can tell a broken
// upload from a full disk.
type bodyReader struct{ r io.Reader }

func (b bodyReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		err = bodyError(err)
	}
	return n, err
}

// ingest validates a completely received file, moves it into place and queues
// it for transcoding. On failure nothing is stored; the caller owns the file at
// path until it has been moved.
func (s *Service) ingest(ctx context.Context, path string, size, ownerID int64, d details, visibility string) (string, error) {
	ext, err := sniffFile(path)
	if err != nil {
		return "", err
	}
	if ext == "" {
		return "", errUnsupported
	}
	// A file that cannot be probed is accepted: the transcode will report what
	// is wrong with it, and ffprobe may simply be missing.
	info, err := probe(ctx, path, ext)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		s.env.Log.Warn("probing an upload failed", "error", err)
	}
	if info.height > maxHeight {
		return "", web.BadRequest("Video resolution exceeds 1080p. Please upload a 1080p or smaller file.")
	}

	id := uuid.NewString()
	rawPath := filepath.Join(s.env.Cfg.RawDir(), id+ext)
	if err := os.Rename(path, rawPath); err != nil {
		return "", err
	}
	// The video and its job are stored together, so a crash cannot leave a video
	// that nothing will process. The file is complete: a browser that goes away
	// now does not undo the upload.
	ctx = context.WithoutCancel(ctx)
	err = db.InTx(ctx, s.env.DB, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO videos (uuid, owner_id, title, description, visibility, status, raw_path, raw_size_bytes)
			VALUES (?, ?, ?, ?, ?, 'uploading', ?, ?)`,
			id, ownerID, d.title, d.description, visibility, rawPath, size)
		if err != nil {
			return err
		}
		videoID, err := res.LastInsertId()
		if err != nil {
			return err
		}
		_, err = jobs.Enqueue(ctx, tx, videoID)
		return err
	})
	if err != nil {
		return "", errors.Join(err, os.Rename(rawPath, path)) // the caller may try again
	}
	return id, nil
}

func sniffFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	head, err := io.ReadAll(io.LimitReader(f, sniffLen))
	return sniff(head), err
}
