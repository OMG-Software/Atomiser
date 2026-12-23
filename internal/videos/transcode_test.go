package videos_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OMG-Software/Atomiser/internal/config"
	"github.com/OMG-Software/Atomiser/internal/roles"
	"github.com/OMG-Software/Atomiser/internal/testutil"
)

// uploaded stores a clip through the site and returns the new video.
func uploaded(h *testutil.Harness, c *testutil.Client, data []byte) stored {
	h.T.Helper()
	r := upload(c, "Clip", data).Want(h.T, 303)
	id := strings.TrimPrefix(r.Header.Get("Location"), "/videos/")
	return stored{int64(h.Int("SELECT id FROM videos WHERE uuid = ?", id)), id, filepath.Join(h.Cfg.VideosDir(), id)}
}

func renditionRows(h *testutil.Harness) string {
	h.T.Helper()
	return h.Text(`SELECT group_concat(label || ':' || height || ':' || status, ' ')
		FROM (SELECT * FROM video_renditions ORDER BY id)`)
}

func TestTranscodeFromUploadToPlayer(t *testing.T) {
	needTranscoding(t)
	h, c := member(t, testutil.WithMail("localhost", 2525))
	h.CreateUser("reader@example.com", roles.Member)
	v := uploaded(h, c, clip(t, "a.mkv", "640x480"))
	raw := h.Text("SELECT raw_path FROM videos")
	// Left behind by an attempt that was cut short.
	h.Exec("INSERT INTO video_renditions (video_id, label, file_path, status) VALUES (?, '720p', 'old', 'ready')", v.id)

	work(h, "done")

	if got := renditionRows(h); got != "480p:480:ready 360p:360:ready" {
		t.Errorf("renditions = %s", got)
	}
	if got := h.Text("SELECT status || duration_seconds FROM videos"); got != "ready1" {
		t.Errorf("video = %s", got)
	}
	if exists(raw) || h.Text("SELECT raw_path FROM videos") != "" {
		t.Error("the original was kept")
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_name,height,pix_fmt",
		"-of", "csv=p=0", filepath.Join(v.dir, "360p.mp4")).Output()
	if err != nil || !strings.Contains(string(out), "h264,360,yuv420p") || !strings.Contains(string(out), "aac") {
		t.Errorf("360p.mp4 is %q, %v", out, err)
	}
	if page := c.Get("/videos/"+v.uuid).Want(t, 200).Text; !strings.Contains(page, "/480p.mp4") {
		t.Error("the player does not offer 480p")
	}
	if r := c.Get("/stream/"+v.uuid+"/480p.mp4").Want(t, 200); !strings.HasPrefix(r.Text[4:], "ftyp") {
		t.Error("the stream is not an MP4")
	}
	if r := c.Get("/thumb/"+v.uuid).Want(t, 200); !strings.HasPrefix(r.Text, "\xff\xd8") {
		t.Error("the thumbnail is not a JPEG")
	}
	if n := notifications(h, "reader@example.com"); n != 1 {
		t.Fatalf("%d notifications, want 1", n)
	}

	// Running the finished job again changes and announces nothing.
	h.Exec("UPDATE transcode_jobs SET status = 'queued'")
	work(h, "done")
	if n := notifications(h, "reader@example.com"); n != 1 || h.Text("SELECT status FROM videos") != "ready" {
		t.Errorf("after a second run: %d notifications, video %s", n, h.Text("SELECT status FROM videos"))
	}
}

func TestTranscodeKeepsOriginalWhenAsked(t *testing.T) {
	needTranscoding(t)
	h, c := member(t, func(cfg *config.Config) { cfg.KeepRawUploads = true })
	uploaded(h, c, clip(t, "a.mp4", "64x48"))
	raw := h.Text("SELECT raw_path FROM videos")
	work(h, "done")
	if !exists(raw) || h.Text("SELECT raw_path FROM videos") != raw {
		t.Error("the original was purged")
	}
	if got := renditionRows(h); got != "360p:48:ready" {
		t.Errorf("a tiny source must still get one rendition, got %s", got)
	}
}

// A full disk, say, that somebody then clears.
func TestTemporaryFailureOfOneQualityIsRetried(t *testing.T) {
	needTranscoding(t)
	fail := failingFFmpeg(t, "*/480p.mp4")
	h := testutil.New(t)
	c := h.LoginAs(h.CreateUser("m@example.com", roles.Member))
	v := uploaded(h, c, clip(t, "a.mp4", "640x480"))
	raw := h.Text("SELECT raw_path FROM videos")
	if err := h.App.Videos.Transcode(t.Context(), task(h, v)); err == nil || !strings.Contains(err.Error(), "1 of 2 qualities failed") {
		t.Fatalf("Transcode = %v", err)
	}
	if h.Text("SELECT status FROM videos") == "ready" || !exists(raw) {
		t.Fatal("published although another attempt may complete it")
	}
	if left := files(h); len(left) != 3 { // original, 360p and thumbnail
		t.Errorf("files: %v", left)
	}
	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}
	work(h, "done")
	if got := renditionRows(h); got != "480p:480:ready 360p:360:ready" || exists(raw) {
		t.Errorf("renditions = %s, original exists: %v", got, exists(raw))
	}
}

func TestPermanentFailureOfOneQualityKeepsTheOriginal(t *testing.T) {
	needTranscoding(t)
	fail := failingFFmpeg(t, "*/480p.mp4")
	h := testutil.New(t, func(cfg *config.Config) { cfg.TranscodeMaxAttempts = 2 })
	c := h.LoginAs(h.CreateUser("m@example.com", roles.Member))
	v := uploaded(h, c, clip(t, "a.mp4", "640x480"))
	raw := h.Text("SELECT raw_path FROM videos")
	work(h, "done")
	if got := h.Text("SELECT v.status || j.attempts FROM videos v, transcode_jobs j"); got != "ready2" {
		t.Errorf("video and attempts = %s", got)
	}
	if got := renditionRows(h); got != "480p:480:failed 360p:360:ready" || !exists(raw) || h.Text("SELECT raw_path FROM videos") != raw {
		t.Errorf("renditions = %s, original exists: %v", got, exists(raw))
	}
	if left := files(h); len(left) != 3 {
		t.Errorf("files: %v", left)
	}
	c.Get("/stream/"+v.uuid+"/360p.mp4").Want(t, 200)

	// An admin can have it completed later.
	admin := h.LoginAs(h.CreateUser("admin@example.com", roles.Admin))
	retry := "/admin/videos/" + v.uuid + "/retry"
	if page := admin.Get("/admin/videos").Want(t, 200).Text; !strings.Contains(page, "incomplete") || !strings.Contains(page, retry) {
		t.Error("the video list does not offer a retry")
	}
	watched := filepath.Join(v.dir, "360p.mp4")
	before, err := os.Stat(watched)
	if err != nil {
		t.Fatal(err)
	}
	// It can be watched all the time, also when the retry fails.
	stillWatched := func(when string) {
		t.Helper()
		c.Get("/stream/"+v.uuid+"/360p.mp4").Want(t, 200)
		c.Get("/thumb/"+v.uuid).Want(t, 200)
		if page := c.Get("/videos/"+v.uuid).Want(t, 200).Text; !strings.Contains(page, "/360p.mp4") {
			t.Errorf("%s: the player does not offer 360p", when)
		}
		if now, err := os.Stat(watched); err != nil || !os.SameFile(before, now) || !now.ModTime().Equal(before.ModTime()) {
			t.Errorf("%s: 360p.mp4 was replaced: %v", when, err)
		}
	}
	admin.Post(retry, nil).Want(t, 303)
	stillWatched("queued")
	writeFile(t, filepath.Join(v.dir, ".tmp-crashed", "480p.mp4"), "half")
	work(h, "failed")
	stillWatched("failed")
	if got := renditionRows(h); got != "480p:480:failed 360p:360:ready" || !exists(raw) {
		t.Errorf("after a failed retry: %s, original exists: %v", got, exists(raw))
	}
	if left := files(h); len(left) != 3 {
		t.Errorf("files after a failed retry: %v", left)
	}

	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}
	h.Exec("UPDATE video_renditions SET height = NULL") // as the Python version left it
	admin.Post(retry, nil).Want(t, 303)
	work(h, "done")
	stillWatched("done")
	if got := h.Text("SELECT group_concat(label || ':' || status, ' ') FROM video_renditions"); got != "480p:ready 360p:ready" || exists(raw) {
		t.Errorf("after a retry: %s, original exists: %v", got, exists(raw))
	}
	c.Get("/stream/"+v.uuid+"/480p.mp4").Want(t, 200)
	if left := files(h); len(left) != 3 { // both qualities and the thumbnail
		t.Errorf("files after a retry: %v", left)
	}
	if page := admin.Get("/admin/videos").Text; strings.Contains(page, "incomplete") || strings.Contains(page, retry) {
		t.Error("the finished video is still listed as incomplete")
	}
}

// A worker that lost its job while it was suspended finishes late. The new owner's
// files and rows, and the original it needs, have to survive that.
func TestLateWorkerCannotTouchTheResult(t *testing.T) {
	needTranscoding(t)
	for name, lostAt := range map[string]int{"before encoding": 3, "after encoding": 4} { // commits: start, thumbnail, rows, 480p
		t.Run(name, func(t *testing.T) {
			h, c := member(t)
			v := uploaded(h, c, clip(t, "a.mp4", "640x480"))
			raw := h.Text("SELECT raw_path FROM videos")
			result := filepath.Join(v.dir, "480p.mp4")
			var made os.FileInfo
			errLost := errors.New("lost")
			late := task(h, v)
			commits, inner := 0, late.Commit
			late.Commit = func(ctx context.Context, fn func(*sql.Tx) error) error {
				commits++
				if commits < lostAt {
					return inner(ctx, fn)
				}
				if commits > lostAt {
					return errLost
				}
				var err error
				if lostAt == 3 {
					err = inner(ctx, fn)
				} else {
					err = errLost
				}
				// The new owner does all of its work before the late one goes on.
				if err := h.App.Videos.Transcode(ctx, task(h, v)); err != nil {
					t.Error(err)
				}
				made, _ = os.Stat(result)
				return err
			}
			if err := h.App.Videos.Transcode(t.Context(), late); !errors.Is(err, errLost) {
				t.Fatalf("Transcode = %v", err)
			}
			if got := renditionRows(h); got != "480p:480:ready 360p:360:ready" || !exists(raw) {
				t.Errorf("renditions = %s, original exists: %v", got, exists(raw))
			}
			if now, err := os.Stat(result); err != nil || !os.SameFile(made, now) || !made.ModTime().Equal(now.ModTime()) {
				t.Errorf("480p.mp4 was changed: %v", err)
			}
			if left := files(h); len(left) != 4 {
				t.Errorf("files: %v", left)
			}
		})
	}
}

func TestPurgeKeepsWhatIsNeeded(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "moved.mp4")
	for name, tc := range map[string]struct {
		status, rendition, raw, path string
		purged                       bool
	}{
		"finished":            {"ready", "ready", "", "", true},
		"not ready":           {"processing", "ready", "", "", false},
		"failed quality":      {"ready", "failed", "", "", false},
		"original is served":  {"ready", "ready", "", "raw", false},
		"outside the uploads": {"ready", "ready", outside, "", false},
	} {
		h := testutil.New(t)
		v := createVideo(h, h.CreateUser("m@example.com", roles.Member), "site", tc.status)
		raw := tc.raw
		if raw == "" {
			raw = filepath.Join(h.Cfg.RawDir(), v.uuid+".mp4")
		}
		writeFile(t, raw, "x")
		h.Exec("UPDATE videos SET raw_path = ?", raw)
		addRendition(h, v, "360p", "360p.mp4", 360)
		path := addRendition(h, v, "720p", "720p.mp4", 720)
		if tc.path == "raw" {
			path = raw
		}
		h.Exec("UPDATE video_renditions SET status = ?, file_path = ? WHERE label = '720p'", tc.rendition, path)
		h.App.Videos.PurgeOriginal(t.Context(), v.id)
		if exists(raw) == tc.purged || (h.Text("SELECT COALESCE(raw_path, '') FROM videos") == "") != tc.purged {
			t.Errorf("%s: file exists: %v, raw_path %q", name, exists(raw), h.Text("SELECT COALESCE(raw_path, '') FROM videos"))
		}
	}
}

func TestTranscodingDisabledServesOriginal(t *testing.T) {
	h, c := member(t, func(cfg *config.Config) { cfg.TranscodeVideo = false })
	data := clip(t, "a.mkv", "64x48")
	v := uploaded(h, c, data)
	work(h, "done")
	if got := renditionRows(h); got != "48p:48:ready" {
		t.Errorf("renditions = %s", got)
	}
	r := c.Get("/stream/"+v.uuid+"/"+v.uuid+".mkv").Want(t, 200)
	if r.Header.Get("Content-Type") != "video/x-matroska" || r.Text != string(data) {
		t.Errorf("served as %s", r.Header.Get("Content-Type"))
	}
}

func TestBrokenVideoFails(t *testing.T) {
	needEncoder(t, "aac") // that is, any ffmpeg at all
	h, c := member(t, func(cfg *config.Config) { cfg.TranscodeMaxAttempts = 2 })
	v := uploaded(h, c, []byte(ftyp))
	work(h, "failed")
	if got := h.Text("SELECT status FROM videos"); got != "failed" {
		t.Errorf("video = %s", got)
	}
	if n := h.Int("SELECT COUNT(*) FROM video_renditions"); n != 3 {
		t.Errorf("%d rendition rows after two attempts, want 3", n)
	}
	if e := h.Text("SELECT last_error FROM transcode_jobs"); !strings.Contains(e, "no usable renditions: ffmpeg:") {
		t.Errorf("last_error = %q", e)
	}
	if !exists(h.Text("SELECT raw_path FROM videos")) {
		t.Error("the original of a failed video was purged, so it cannot be retried")
	}
	c.Get("/videos/"+v.uuid).Want(t, 200)
}

// startTranscode runs a transcode in the background and waits until its
// renditions are under way.
func startTranscode(ctx context.Context, h *testutil.Harness, v stored) <-chan error {
	h.T.Helper()
	work := task(h, v)
	result := make(chan error, 1)
	go func() { result <- h.App.Videos.Transcode(ctx, work) }()
	eventually(h.T, func() bool { return h.Int("SELECT COUNT(*) FROM video_renditions") > 0 })
	return result
}

func TestDeleteDuringTranscodeLeavesNothing(t *testing.T) {
	needTranscoding(t)
	h, c := member(t)
	v := uploaded(h, c, clip(t, "a.mp4", "640x480"))
	late := task(h, v)
	result := startTranscode(context.Background(), h, v)
	c.Post("/videos/"+v.uuid+"/delete", nil).Want(t, 303)
	t.Log("interrupted transcode:", <-result)
	// A worker that read the job just before the deletion starts late.
	if err := h.App.Videos.Transcode(t.Context(), late); err == nil {
		t.Error("transcoding a deleted video succeeded")
	}
	if left := files(h); len(left) > 0 || exists(v.dir) {
		t.Errorf("left %v", left)
	}
}

func TestCancelledTranscodeDoesNotFailTheVideo(t *testing.T) {
	needTranscoding(t)
	h, c := member(t)
	v := uploaded(h, c, clip(t, "a.mp4", "640x480"))
	ctx, cancel := context.WithCancel(t.Context())
	result := startTranscode(ctx, h, v)
	cancel()
	if err := <-result; err == nil {
		t.Skip("the transcode finished first")
	}
	if n := h.Int("SELECT COUNT(*) FROM video_renditions WHERE status = 'failed'"); n != 0 {
		t.Error("an interrupted rendition was recorded as failed")
	}
	if got := h.Text("SELECT status FROM videos"); got != "processing" {
		t.Errorf("video = %s", got)
	}
	if !exists(h.Text("SELECT raw_path FROM videos")) {
		t.Error("the original is gone")
	}
}
