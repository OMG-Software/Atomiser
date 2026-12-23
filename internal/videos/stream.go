package videos

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"

	"github.com/OMG-Software/Atomiser/internal/web"
)

func (s *Service) stream(w http.ResponseWriter, r *http.Request, user *web.User) error {
	v, err := s.find(r.Context(), r.PathValue("uuid"))
	if err != nil {
		return err
	}
	if v.Status != "ready" {
		return web.NotFound("Video not ready")
	}
	if err := v.checkVisible(user); err != nil {
		return err
	}
	list, err := s.playable(r.Context(), v)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(list, func(p playableRendition) bool { return p.Filename == r.PathValue("filename") })
	if i < 0 {
		return web.NotFound("Rendition not found")
	}
	// The original itself is served when transcoding is turned off.
	contentType := "video/mp4"
	if f, ok := formats[filepath.Ext(list[i].path)]; ok {
		contentType = f.contentType
	}
	return s.serveFile(w, r, list[i].path, contentType)
}

func (s *Service) thumbnail(w http.ResponseWriter, r *http.Request, user *web.User) error {
	v, err := s.find(r.Context(), r.PathValue("uuid"))
	if err != nil {
		return err
	}
	if err := v.checkVisible(user); err != nil {
		return err
	}
	if v.Thumbnail == "" {
		return web.NotFound("Thumbnail not found")
	}
	return s.serveFile(w, r, v.Thumbnail, "image/jpeg")
}

// serveFile sends an authorised file. In production nginx does it, from an
// internal location that maps to the upload directory.
func (s *Service) serveFile(w http.ResponseWriter, r *http.Request, path, contentType string) error {
	full, relative, err := s.locate(path)
	if err != nil {
		s.env.Log.Warn("stored file unavailable", "path", path, "error", err)
		return web.NotFound("File missing")
	}
	file, err := os.Open(full)
	if err != nil {
		return web.NotFound("File missing")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return web.NotFound("File missing")
	}

	w.Header().Set("Content-Type", contentType)
	// A CDN in front of the site must never keep a copy: it would serve it
	// without asking who is signed in.
	w.Header().Set("Cache-Control", "private")
	if s.env.Cfg.Production {
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("X-Accel-Redirect", (&url.URL{Path: "/internal/" + filepath.ToSlash(relative)}).EscapedPath())
		return nil
	}
	http.ServeContent(w, r, "", info.ModTime(), file)
	return nil
}
