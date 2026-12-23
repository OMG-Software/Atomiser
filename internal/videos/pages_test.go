package videos_test

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OMG-Software/Atomiser/internal/config"
	"github.com/OMG-Software/Atomiser/internal/roles"
	"github.com/OMG-Software/Atomiser/internal/testutil"
)

func TestEverythingRequiresLogin(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	v := createVideo(h, h.CreateUser("m@example.com", roles.Member), "site", "ready")
	c := h.Client()
	for _, path := range []string{"/", "/upload", "/videos/" + v.uuid, "/videos/" + v.uuid + "/status",
		"/stream/" + v.uuid + "/720p.mp4", "/thumb/" + v.uuid} {
		r := c.Get(path).Want(t, http.StatusSeeOther)
		if !strings.HasPrefix(r.Header.Get("Location"), "/auth/login") {
			t.Errorf("%s redirects to %s", path, r.Header.Get("Location"))
		}
	}
	for _, path := range []string{"/upload", "/upload/chunk", "/upload/complete", "/videos/" + v.uuid + "/delete"} {
		c.Post(path, nil).Want(t, http.StatusSeeOther)
	}
}

func TestFeed(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	u := h.CreateUser("m@example.com", roles.Member)
	c := h.LoginAs(u)
	if page := c.Get("/").Want(t, 200); !strings.Contains(page.Text, "No videos yet") {
		t.Fatal(page.Text)
	}
	c.Get("/nonsense").Want(t, 404)

	createVideo(h, u, "private", "ready")
	createVideo(h, u, "site", "processing")
	for i := range 13 {
		v := createVideo(h, u, "site", "ready")
		h.Exec("UPDATE videos SET title = ? WHERE id = ?", fmt.Sprintf("<b>Clip %d.</b>", i), v.id)
	}
	// An account without a display name must not expose its email address.
	h.Exec("UPDATE users SET display_name = NULL")

	first, second := c.Get("/").Want(t, 200).Text, c.Get("/?page=2").Want(t, 200).Text
	if n := strings.Count(first, "<article"); n != 12 {
		t.Errorf("page 1 shows %d videos", n)
	}
	if !strings.Contains(first, "&lt;b&gt;Clip 12.") || strings.Contains(first, "Clip 0.") || !strings.Contains(second, "Clip 0.") {
		t.Error("videos are not newest first")
	}
	if !strings.Contains(first, "Next →") || strings.Contains(first, "Previous") {
		t.Error("page 1 has the wrong links")
	}
	if strings.Contains(second, "Next →") || !strings.Contains(second, "Previous") {
		t.Error("the last page has the wrong links")
	}
	if strings.Contains(first, "m@example.com") {
		t.Error("the feed shows an email address")
	}
	for _, page := range []string{"0", "-1", "x", "9223372036854775807"} {
		if got := c.Get("/?page="+page).Want(t, 200).Text; !strings.Contains(got, "Clip 12.") {
			t.Errorf("page=%s does not fall back to the first page", page)
		}
	}
}

func TestPrivateVideo(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	owner := h.CreateUser("owner@example.com", roles.Member)
	v := createVideo(h, owner, "private", "ready")
	addRendition(h, v, "720p", "720p.mp4", 720)
	writeFile(t, filepath.Join(v.dir, "poster.jpg"), "jpeg")
	h.Exec("UPDATE videos SET thumbnail_path = ? WHERE id = ?", filepath.Join(v.dir, "poster.jpg"), v.id)

	ownerClient := h.LoginAs(owner)
	for _, tt := range []struct {
		client *testutil.Client
		want   int
	}{
		{h.LoginAs(h.CreateUser("stranger@example.com", roles.Member)), 403},
		{ownerClient, 200},
		{h.LoginAs(h.CreateUser("admin@example.com", roles.Admin)), 200},
	} {
		for _, path := range []string{"/videos/" + v.uuid, "/videos/" + v.uuid + "/status",
			"/stream/" + v.uuid + "/720p.mp4", "/thumb/" + v.uuid} {
			tt.client.Get(path).Want(t, tt.want)
		}
	}
	for _, path := range []string{"/videos/none", "/videos/none/status", "/stream/none/720p.mp4", "/thumb/none"} {
		ownerClient.Get(path).Want(t, 404)
	}
}

func TestPlayer(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	u := h.CreateUser("m@example.com", roles.Member)
	member, admin := h.LoginAs(u), h.LoginAs(h.CreateUser("a@example.com", roles.Admin))

	t.Run("orders old rows without a height by label", func(t *testing.T) {
		v := createVideo(h, u, "site", "ready")
		addRendition(h, v, "360p", "360p.mp4", nil)
		addRendition(h, v, "720p", "720p.mp4", nil)
		addRendition(h, v, "480p", "480p.mp4", 480)
		addRendition(h, v, "720p", "720p.mp4", nil) // left by an earlier attempt
		page := member.Get("/videos/"+v.uuid).Want(t, 200).Text
		if !strings.Contains(page, `src="/stream/`+v.uuid+`/720p.mp4"`) || !strings.Contains(page, `id="quality-select"`) {
			t.Error("720p is not the default source")
		}
		if n := strings.Count(page, "<option value=\"/stream/"); n != 3 {
			t.Errorf("%d qualities offered, want 3", n)
		}
	})
	t.Run("single quality has no selector", func(t *testing.T) {
		v := createVideo(h, u, "site", "ready")
		addRendition(h, v, "720p", "720p.mp4", 720)
		page := member.Get("/videos/"+v.uuid).Want(t, 200).Text
		if !strings.Contains(page, `id="video-player"`) || strings.Contains(page, `id="quality-select"`) {
			t.Error(page)
		}
	})
	t.Run("processing", func(t *testing.T) {
		v := createVideo(h, u, "site", "processing")
		addRendition(h, v, "720p", "720p.mp4", 720)
		h.Exec("INSERT INTO video_renditions (video_id, label, file_path) VALUES (?, '480p', 'b.mp4')", v.id)
		page := member.Get("/videos/"+v.uuid).Want(t, 200).Text
		// The stream refuses until the video is ready, so there is no player yet.
		if !strings.Contains(page, `id="processing-panel"`) || strings.Contains(page, `id="video-player"`) {
			t.Error(page)
		}
		if !strings.Contains(page, `style="width: 50%"`) {
			t.Error("progress is not shown")
		}
		var got map[string]any
		member.Get("/videos/"+v.uuid+"/status").Want(t, 200).JSON(t, &got)
		want := map[string]any{"status": "processing", "ready": false, "renditions_ready": 1, "renditions_total": 2, "percent": 50}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("status = %v, want %v", got, want)
		}
	})
	t.Run("failed", func(t *testing.T) {
		v := createVideo(h, u, "site", "failed")
		h.Exec("INSERT INTO transcode_jobs (video_id, status, attempts, last_error) VALUES (?, 'failed', 3, 'secret path')", v.id)
		page := member.Get("/videos/"+v.uuid).Want(t, 200).Text
		if !strings.Contains(page, "could not be processed") || strings.Contains(page, "secret path") {
			t.Error("wrong page for a member")
		}
		page = admin.Get("/videos/"+v.uuid).Want(t, 200).Text
		if !strings.Contains(page, "secret path") || !strings.Contains(page, "after 3 attempts") || !strings.Contains(page, "/retry") {
			t.Error("wrong page for an admin")
		}
	})
	t.Run("ready without renditions does not poll", func(t *testing.T) {
		v := createVideo(h, u, "site", "ready")
		if page := member.Get("/videos/"+v.uuid).Want(t, 200).Text; strings.Contains(page, "processing-panel") {
			t.Error("the page would reload forever")
		}
	})
}

func TestEdit(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	owner := h.CreateUser("owner@example.com", roles.Member)
	v := createVideo(h, owner, "private", "processing")
	path := "/videos/" + v.uuid + "/edit"
	c := h.LoginAs(owner)
	row := func() string {
		return h.Text("SELECT title || '|' || COALESCE(description, '') || '|' || visibility FROM videos WHERE id = ?", v.id)
	}

	// Browsers count a line break as one character but send two.
	r := c.Post(path, url.Values{"title": {" New "}, "description": {strings.Repeat("a\r\n", 2499) + "b"}}).Want(t, 303)
	if r.Header.Get("Location") != "/videos/"+v.uuid+"?success=1" {
		t.Error(r.Header.Get("Location"))
	}
	if row() != "New|"+strings.Repeat("a\n", 2499)+"b|private" {
		t.Error("not saved, or no longer private")
	}
	if n := h.Int("SELECT COUNT(*) FROM audit_log WHERE action = 'video_visibility_changed'"); n != 0 {
		t.Error("audited a visibility change that did not happen")
	}
	h.LoginAs(h.CreateUser("a@example.com", roles.Admin)).
		Post(path, url.Values{"title": {"By admin"}, "visibility": {"site"}}).Want(t, 303)
	if row() != "By admin||site" {
		t.Error(row())
	}
	if n := h.Int("SELECT COUNT(*) FROM audit_log WHERE action = 'video_visibility_changed'"); n != 1 {
		t.Error("visibility change not audited")
	}

	for name, tt := range map[string]struct {
		client *testutil.Client
		form   url.Values
		want   int
	}{
		"blank title":      {c, url.Values{"title": {"  "}}, 400},
		"no title":         {c, nil, 400},
		"long title":       {c, url.Values{"title": {strings.Repeat("é", 201)}}, 400},
		"long description": {c, url.Values{"title": {"x"}, "description": {strings.Repeat("é", 5001)}}, 400},
		"bad visibility":   {c, url.Values{"title": {"x"}, "visibility": {"everyone"}}, 400},
		"no csrf":          {c, url.Values{"csrf": {""}, "title": {"x"}}, 403},
		"stranger":         {h.LoginAs(h.CreateUser("s@example.com", roles.Member)), url.Values{"title": {"x"}}, 403},
	} {
		if r := tt.client.Post(path, tt.form); r.StatusCode != tt.want {
			t.Errorf("%s: %d, want %d", name, r.StatusCode, tt.want)
		}
	}
	c.Post("/videos/none/edit", url.Values{"title": {"x"}}).Want(t, 404)
	if row() != "By admin||site" {
		t.Error("a rejected edit changed the video")
	}
}

func notifications(h *testutil.Harness, email string) int {
	h.T.Helper()
	return h.Int("SELECT COUNT(*) FROM email_queue WHERE kind = 'new_video' AND to_address = ?", email)
}

func TestPublishingNotifiesOnce(t *testing.T) {
	t.Parallel()
	h := testutil.New(t, testutil.WithMail("localhost", 2525))
	owner := h.CreateUser("owner@example.com", roles.Member)
	h.CreateUser("reader@example.com", roles.Member)
	v := createVideo(h, owner, "private", "ready")
	c := h.LoginAs(owner)
	c.Post("/videos/"+v.uuid+"/edit", url.Values{"title": {"x"}}).Want(t, 303)
	if notifications(h, "reader@example.com") != 0 {
		t.Fatal("a private video was announced")
	}
	for _, visibility := range []string{"site", "private", "site"} {
		c.Post("/videos/"+v.uuid+"/edit", url.Values{"title": {"x"}, "visibility": {visibility}}).Want(t, 303)
		if n := notifications(h, "reader@example.com"); n != 1 {
			t.Fatalf("%d notifications after changing to %s, want 1", n, visibility)
		}
	}
}

func TestDelete(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	member := h.CreateUser("m@example.com", roles.Member)
	admin := h.CreateUser("a@example.com", roles.Admin)
	boss := h.CreateUser("c@example.com", roles.Configurator)

	for name, tt := range map[string]struct {
		owner, by testutil.User
		want      int
		location  string
	}{
		"own":                          {member, member, 303, "/profile"},
		"admin deletes member's":       {member, admin, 303, "/admin/videos"},
		"member deletes admin's":       {admin, member, 403, ""},
		"admin deletes configurator's": {boss, admin, 403, ""},
		"configurator deletes own":     {boss, boss, 303, "/profile"},
	} {
		t.Run(name, func(t *testing.T) {
			v := createVideo(h, tt.owner, "site", "ready")
			rendition := addRendition(h, v, "720p", "720p.mp4", 720)
			raw := filepath.Join(h.Cfg.RawDir(), v.uuid+".mp4")
			writeFile(t, raw, "raw")
			outside := filepath.Join(t.TempDir(), "outside.jpg")
			writeFile(t, outside, "not ours")
			h.Exec("UPDATE videos SET raw_path = ?, thumbnail_path = ? WHERE id = ?", raw, outside, v.id)

			c := h.LoginAs(tt.by)
			c.Post("/videos/"+v.uuid+"/delete", url.Values{"csrf": {"wrong"}}).Want(t, 403)
			r := c.Post("/videos/"+v.uuid+"/delete", nil).Want(t, tt.want)
			if r.Header.Get("Location") != tt.location {
				t.Errorf("redirected to %q", r.Header.Get("Location"))
			}
			deleted := tt.want == 303
			for _, path := range []string{rendition, raw, v.dir} {
				if exists(path) == deleted {
					t.Errorf("%s: exists = %v", path, exists(path))
				}
			}
			if !exists(outside) {
				t.Error("deleted a file outside the upload directory")
			}
			if gone := h.Int("SELECT COUNT(*) FROM videos WHERE id = ?", v.id) == 0; gone != deleted {
				t.Errorf("row gone = %v", gone)
			}
			if audited := h.Int("SELECT COUNT(*) FROM audit_log WHERE action = 'video_deleted' AND target_id = ?", v.uuid) == 1; audited != deleted {
				t.Errorf("audited = %v", audited)
			}
		})
	}
}

// A damaged row must never widen what Delete removes.
func TestDeleteRefusesBadUUID(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	u := h.CreateUser("m@example.com", roles.Member)
	other := addRendition(h, createVideo(h, u, "site", "ready"), "720p", "720p.mp4", 720)
	for _, id := range []string{"", ".", "..", "a/.."} {
		row := h.Exec("INSERT INTO videos (uuid, owner_id, title) VALUES (?, ?, 'x')", id, u.ID)
		if err := h.App.Videos.Delete(t.Context(), row); err == nil {
			t.Errorf("uuid %q accepted", id)
		}
	}
	if !exists(other) {
		t.Fatal("another video's files were removed")
	}
}

func TestStream(t *testing.T) {
	t.Parallel()
	for _, production := range []bool{false, true} {
		t.Run(fmt.Sprintf("production=%v", production), func(t *testing.T) {
			h := testutil.New(t, func(c *config.Config) { c.Production = production })
			u := h.CreateUser("m@example.com", roles.Member)
			v := createVideo(h, u, "site", "ready")
			addRendition(h, v, "720p", "720p.mp4", 720)
			addRendition(h, v, "original", "my clip%1.webm", nil)
			c := h.LoginAs(u)
			base := "/stream/" + v.uuid + "/"

			r := c.Get(base+"720p.mp4").Want(t, 200)
			if r.Header.Get("Content-Type") != "video/mp4" || r.Header.Get("Accept-Ranges") != "bytes" ||
				r.Header.Get("Cache-Control") != "private" {
				t.Errorf("headers: %v", r.Header)
			}
			r2 := c.Get(base+"my%20clip%251.webm").Want(t, 200)
			if r2.Header.Get("Content-Type") != "video/webm" {
				t.Errorf("content type %s", r2.Header.Get("Content-Type"))
			}
			if production {
				if got := r.Header.Get("X-Accel-Redirect"); got != "/internal/videos/"+v.uuid+"/720p.mp4" || r.Text != "" {
					t.Errorf("X-Accel-Redirect %q, body %q", got, r.Text)
				}
				if got := r2.Header.Get("X-Accel-Redirect"); got != "/internal/videos/"+v.uuid+"/my%20clip%251.webm" {
					t.Errorf("not escaped: %q", got)
				}
			} else {
				if r.Text != "content of 720p.mp4" || r.Header.Get("X-Accel-Redirect") != "" {
					t.Errorf("body %q", r.Text)
				}
				c.Header.Set("Range", "bytes=0-6")
				if part := c.Get(base+"720p.mp4").Want(t, 206); part.Text != "content" {
					t.Errorf("range returned %q", part.Text)
				}
				c.Header.Del("Range")
			}

			// % and _ are not wildcards, and a suffix is not a match.
			for _, name := range []string{"%25", "%25.mp4", "____.mp4", "p.mp4", "x%2F720p.mp4"} {
				c.Get(base+name).Want(t, 404)
			}
			h.Exec("UPDATE videos SET status = 'processing' WHERE id = ?", v.id)
			c.Get(base+"720p.mp4").Want(t, 404)
		})
	}
}

func TestFilesOutsideUploadDirAreNotServed(t *testing.T) {
	t.Parallel()
	h := testutil.New(t)
	u := h.CreateUser("m@example.com", roles.Member)
	c := h.LoginAs(u)
	v := createVideo(h, u, "site", "ready")
	secret := filepath.Join(t.TempDir(), "secret.mp4")
	writeFile(t, secret, "secret")
	link := filepath.Join(v.dir, "link.mp4")
	if err := os.MkdirAll(v.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, link); err != nil {
		t.Skip(err)
	}
	for _, path := range []string{secret, link, v.dir, filepath.Join(v.dir, "missing.mp4")} {
		h.Exec("UPDATE videos SET thumbnail_path = ? WHERE id = ?", path, v.id)
		h.Exec("DELETE FROM video_renditions")
		h.Exec("INSERT INTO video_renditions (video_id, label, file_path, status) VALUES (?, 'x', ?, 'ready')", v.id, path)
		c.Get("/thumb/"+v.uuid).Want(t, 404)
		c.Get("/stream/"+v.uuid+"/"+filepath.Base(path)).Want(t, 404)
	}
}
