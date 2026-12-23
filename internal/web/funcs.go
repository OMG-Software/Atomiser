package web

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/OMG-Software/Atomiser/internal/db"
	webassets "github.com/OMG-Software/Atomiser/web"
)

func templateFuncs() template.FuncMap {
	return template.FuncMap{
		"asset":       assetURL,
		"timeago":     func(t db.Time) string { return timeAgo(t, time.Now()) },
		"duration":    Duration,
		"initials":    Initials,
		"avatarColor": avatarColor,
		"device":      Device,
		"fileSize":    FileSize,
		"add":         func(a, b int) int { return a + b },
	}
}

var assetHashes = func() map[string]string {
	hashes := map[string]string{}
	err := fs.WalkDir(webassets.FS, "static", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		body, err := fs.ReadFile(webassets.FS, name)
		sum := sha256.Sum256(body)
		hashes[strings.TrimPrefix(name, "static/")] = hex.EncodeToString(sum[:6])
		return err
	})
	if err != nil {
		panic(err) // the files are compiled in
	}
	return hashes
}()

// assetURL returns the URL of a static file, versioned by content so it can be
// cached forever.
func assetURL(name string) (string, error) {
	hash, ok := assetHashes[name]
	if !ok {
		return "", fmt.Errorf("no such static file %q", name)
	}
	return "/static/" + name + "?v=" + hash, nil
}

// StaticHandler serves the embedded static files. Versioned URLs are cached
// forever; anything else is revalidated.
func StaticHandler() http.Handler {
	root, err := fs.Sub(webassets.FS, "static")
	if err != nil {
		panic(err)
	}
	files := http.StripPrefix("/static/", http.FileServerFS(root))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hash, ok := assetHashes[strings.TrimPrefix(r.URL.Path, "/static/")]
		if !ok { // also keeps directory listings private
			http.NotFound(w, r)
			return
		}
		w.Header().Set("ETag", `"`+hash+`"`)
		if r.URL.Query().Get("v") == hash {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		files.ServeHTTP(w, r)
	})
}

func timeAgo(t db.Time, now time.Time) string {
	if !t.Valid() {
		return ""
	}
	mins := int(now.Sub(t.Time) / time.Minute)
	hours, days := mins/60, mins/(60*24)
	switch {
	case mins < 1:
		return "just now"
	case mins < 60:
		return fmt.Sprintf("%dm ago", mins)
	case hours < 24:
		return fmt.Sprintf("%dh ago", hours)
	case days < 30:
		return fmt.Sprintf("%dd ago", days)
	case days < 365:
		return fmt.Sprintf("%dmo ago", days/30)
	}
	return fmt.Sprintf("%dy ago", days/365)
}

// Duration formats seconds as H:MM:SS or M:SS, or "" when unknown.
func Duration(seconds int64) string {
	if seconds <= 0 {
		return ""
	}
	h, m, s := seconds/3600, seconds/60%60, seconds%60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

// Initials derives up to two uppercase initials from a name or email address.
func Initials(name string) string {
	name = strings.TrimSpace(name)
	if local, _, isEmail := strings.Cut(name, "@"); isEmail && !strings.Contains(name, " ") {
		name = local
	}
	parts := strings.FieldsFunc(name, func(c rune) bool { return unicode.IsSpace(c) || c == '_' || c == '.' })
	switch len(parts) {
	case 0:
		return "?"
	case 1:
		r := []rune(parts[0])
		return strings.ToUpper(string(r[:min(2, len(r))]))
	}
	first, last := []rune(parts[0]), []rune(parts[len(parts)-1])
	return strings.ToUpper(string(first[:1]) + string(last[:1]))
}

// avatarColor picks a stable colour from a name.
func avatarColor(name string) template.CSS {
	sum := 0
	for _, c := range name {
		sum += int(c)
	}
	return template.CSS(fmt.Sprintf("hsl(%d, 62%%, 52%%)", sum%360))
}

// Device turns a User-Agent into a short "Browser on OS" label. It only has to
// help someone recognise their own devices.
func Device(ua string) string {
	ua = strings.TrimSpace(ua)
	if ua == "" {
		return "Unknown device"
	}
	// Order matters: Edge and Opera also claim Chrome, and Chromium claims Safari.
	browser := firstMatch(ua, [][2]string{
		{"Edg/", "Edge"}, {"OPR/", "Opera"}, {"Firefox/", "Firefox"}, {"Chrome/", "Chrome"}, {"Safari/", "Safari"},
	})
	system := firstMatch(ua, [][2]string{
		{"Windows", "Windows"}, {"iPhone", "iPhone"}, {"iPad", "iPad"}, {"Android", "Android"},
		{"Mac OS X", "macOS"}, {"Macintosh", "macOS"}, {"CrOS", "ChromeOS"}, {"Linux", "Linux"},
	})
	switch {
	case browser != "" && system != "":
		return browser + " on " + system
	case browser != "" || system != "":
		return browser + system
	}
	r := []rune(ua)
	return string(r[:min(40, len(r))])
}

func firstMatch(s string, table [][2]string) string {
	for _, row := range table {
		if strings.Contains(s, row[0]) {
			return row[1]
		}
	}
	return ""
}

// FileSize renders a byte count, e.g. "1.5 MB".
func FileSize(n int64) string {
	size := float64(n)
	for _, unit := range []string{"B", "KB", "MB", "GB"} {
		if size < 1024 {
			return fmt.Sprintf("%.1f %s", size, unit)
		}
		size /= 1024
	}
	return fmt.Sprintf("%.1f TB", size)
}
