package videos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/OMG-Software/Atomiser/internal/web"
)

// Chunked upload, for files larger than the request size a CDN lets through.
//
// The browser splits the file and posts each piece to /upload/chunk. The pieces
// are assembled in uploads/raw/.staging/<upload id>.part, described by a .meta
// file next to it. /upload/complete then validates the result exactly like a
// single upload.

const (
	maxChunkBytes = 100 << 20
	maxChunks     = 10_000
	stagingMaxAge = 6 * time.Hour
)

var (
	uploadIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

	// Also returned for an upload that belongs to someone else.
	errNoSession  = web.BadRequest("Upload session not found")
	errIncomplete = web.BadRequest("Upload incomplete")
)

// staged describes a partly received upload. The layout and details are fixed
// by the first chunk. The JSON names match the files written before the Go port.
type staged struct {
	OwnerID     int64  `json:"owner_id"`
	Total       int    `json:"total"`
	ChunkSize   int64  `json:"chunk_size"`
	TotalSize   int64  `json:"total_size"`
	Received    []int  `json:"received"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Visibility  string `json:"visibility"`
}

func (s *Service) uploadChunk(w http.ResponseWriter, r *http.Request, user *web.User) error {
	defer drain(r)
	fields, body, err := s.readForm(w, r, "chunk", maxChunkBytes)
	if err != nil {
		return err
	}
	id := fields["upload_id"]
	if !uploadIDPattern.MatchString(id) {
		return web.BadRequest("Invalid upload id")
	}
	index, layout, err := s.parseLayout(fields)
	if err != nil {
		return err
	}
	unlock, err := s.uploads.lock(r.Context(), id)
	if err != nil {
		return err
	}
	defer unlock()
	s.sweepStaging(id)

	partPath, metaPath := s.stagingPaths(id)
	meta, err := readStaged(metaPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		d, err := cleanDetails(fields["title"], fields["description"])
		if err != nil {
			return err
		}
		meta = layout
		meta.OwnerID, meta.Title, meta.Description = user.ID, d.title, d.description
		meta.Visibility = visibilityOrSite(fields["visibility"])
		// Claims the id before any data is stored under it.
		if err := writeStaged(metaPath, meta); err != nil {
			return err
		}
	case err != nil:
		return err
	case meta.OwnerID != user.ID:
		return errNoSession
	case meta.Total != layout.Total || meta.ChunkSize != layout.ChunkSize || meta.TotalSize != layout.TotalSize:
		return web.BadRequest("The chunks of this upload do not fit together. Please start again.")
	}

	offset := int64(index) * meta.ChunkSize
	if err := receiveChunk(partPath, body, offset, min(meta.ChunkSize, meta.TotalSize-offset)); err != nil {
		return err
	}
	// A repeated chunk is normal: the browser retries when it misses a response.
	if !slices.Contains(meta.Received, index) {
		meta.Received = append(meta.Received, index)
	}
	if err := writeStaged(metaPath, meta); err != nil {
		return err
	}
	return web.JSON(w, http.StatusOK, map[string]any{"ok": true, "index": index, "received": len(meta.Received)})
}

func (s *Service) uploadComplete(w http.ResponseWriter, r *http.Request, user *web.User) error {
	if err := s.env.ParseForm(w, r); err != nil {
		return err
	}
	id := r.PostFormValue("upload_id")
	if !uploadIDPattern.MatchString(id) {
		return web.BadRequest("Invalid upload id")
	}
	unlock, err := s.uploads.lock(r.Context(), id)
	if err != nil {
		return err
	}
	defer unlock()

	partPath, metaPath := s.stagingPaths(id)
	meta, err := readStaged(metaPath)
	if errors.Is(err, os.ErrNotExist) || err == nil && meta.OwnerID != user.ID {
		return errNoSession
	}
	if err != nil {
		return err
	}
	if len(meta.Received) != meta.Total {
		return errIncomplete
	}
	info, err := os.Stat(partPath)
	if errors.Is(err, os.ErrNotExist) || err == nil && info.Size() != meta.TotalSize {
		return errIncomplete
	}
	if err != nil {
		return err
	}
	if info.Size() > s.env.Cfg.MaxUploadBytes() {
		return errors.Join(errTooLarge, removeStaged(partPath, metaPath))
	}
	// Checked again because uploads begun before the Go port were not.
	d, err := cleanDetails(meta.Title, meta.Description)
	if err != nil {
		return errors.Join(err, removeStaged(partPath, metaPath))
	}
	videoUUID, err := s.ingest(r.Context(), partPath, info.Size(), user.ID, d, visibilityOrSite(meta.Visibility))
	if err != nil {
		var rejected *web.HTTPError
		if errors.As(err, &rejected) {
			err = errors.Join(err, removeStaged(partPath, metaPath))
		}
		return err
	}
	if err := removeStaged(partPath, metaPath); err != nil {
		s.env.Log.Warn("removing a finished upload session", "error", err)
	}
	return web.JSON(w, http.StatusOK, map[string]string{"uuid": videoUUID})
}

// parseLayout validates the numbers sent with every chunk.
func (s *Service) parseLayout(fields map[string]string) (index int, layout staged, err error) {
	var n [4]int64
	for i, name := range []string{"index", "total", "chunk_size", "total_size"} {
		if n[i], err = strconv.ParseInt(fields[name], 10, 64); err != nil {
			return 0, staged{}, web.BadRequest("Missing or invalid " + name)
		}
	}
	idx, total, chunkSize, totalSize := n[0], n[1], n[2], n[3]
	switch {
	case totalSize > s.env.Cfg.MaxUploadBytes():
		return 0, staged{}, errTooLarge
	case totalSize < 1:
		return 0, staged{}, web.BadRequest("The file is empty.")
	case chunkSize < 1 || chunkSize > maxChunkBytes:
		return 0, staged{}, web.BadRequest("Invalid chunk size")
	case total != (totalSize+chunkSize-1)/chunkSize || total > maxChunks:
		return 0, staged{}, web.BadRequest("Invalid number of chunks")
	case idx < 0 || idx >= total:
		return 0, staged{}, web.BadRequest("Invalid chunk index")
	}
	return int(idx), staged{Total: int(total), ChunkSize: chunkSize, TotalSize: totalSize}, nil
}

// receiveChunk writes a chunk, which must be exactly size bytes, at offset.
func receiveChunk(path string, body io.Reader, offset, size int64) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	body = bodyReader{body}
	n, err := io.Copy(io.NewOffsetWriter(f, offset), io.LimitReader(body, size))
	if err != nil {
		return err
	}
	extra, err := io.CopyN(io.Discard, body, 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if n != size || extra > 0 {
		return web.BadRequest("Chunk does not have the declared size")
	}
	return f.Close()
}

func (s *Service) stagingPaths(id string) (part, meta string) {
	base := filepath.Join(s.env.Cfg.StagingDir(), id)
	return base + ".part", base + ".meta"
}

// readStaged returns os.ErrNotExist for a damaged file as well, which the Python
// version could leave behind. Nothing can be done with one but start again.
func readStaged(path string) (staged, error) {
	var m staged
	raw, err := os.ReadFile(path)
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return staged{}, fmt.Errorf("%w: %s: %v", os.ErrNotExist, path, err)
	}
	return m, nil
}

// writeStaged replaces the file in one step, so a crash cannot leave half of it.
func writeStaged(path string, m staged) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", raw, 0o644); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func removeStaged(paths ...string) error {
	var errs []error
	for _, path := range paths {
		if err := os.Remove(path); !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// sweepStaging removes uploads nobody has added to for a long time, apart from
// the one with the id current, which is being resumed.
func (s *Service) sweepStaging(current string) {
	entries, err := os.ReadDir(s.env.Cfg.StagingDir())
	if err != nil {
		s.env.Log.Warn("reading the staging directory", "error", err)
		return
	}
	for _, entry := range entries {
		if id, _, _ := strings.Cut(entry.Name(), "."); current != "" && id == current {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || time.Since(info.ModTime()) < stagingMaxAge {
			continue
		}
		if err := removeStaged(filepath.Join(s.env.Cfg.StagingDir(), entry.Name())); err != nil {
			s.env.Log.Warn("removing an abandoned upload", "error", err)
		}
	}
}

// keyedLock is a set of mutexes identified by name. Waiting can be cancelled.
type keyedLock struct {
	mu   sync.Mutex
	held map[string]chan struct{} // closed on release
}

func (l *keyedLock) lock(ctx context.Context, key string) (unlock func(), err error) {
	for {
		l.mu.Lock()
		released, busy := l.held[key]
		if !busy {
			if l.held == nil {
				l.held = map[string]chan struct{}{}
			}
			mine := make(chan struct{})
			l.held[key] = mine
			l.mu.Unlock()
			return func() {
				l.mu.Lock()
				delete(l.held, key)
				l.mu.Unlock()
				close(mine)
			}, nil
		}
		l.mu.Unlock()
		select {
		case <-released:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}
