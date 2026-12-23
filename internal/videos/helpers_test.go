package videos_test

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/OMG-Software/Atomiser/internal/config"
	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/jobs"
	"github.com/OMG-Software/Atomiser/internal/testutil"
)

// ftyp is recognised as an MP4 but cannot be probed.
const ftyp = "\x00\x00\x00\x1cftypisom\x00\x00\x02\x00isomiso2avc1mp01"

var clips = struct {
	sync.Mutex
	dir  string
	data map[string][]byte
}{data: map[string][]byte{}}

func TestMain(m *testing.M) {
	code := m.Run()
	if clips.dir != "" {
		os.RemoveAll(clips.dir)
	}
	os.Exit(code)
}

var encoders = sync.OnceValue(func() string {
	out, _ := exec.Command("ffmpeg", "-hide_banner", "-encoders").Output()
	return string(out)
})

// needEncoder skips the test unless ffmpeg is installed with an encoder.
func needEncoder(t *testing.T, name string) {
	t.Helper()
	if !strings.Contains(encoders(), " "+name+" ") {
		t.Skipf("no ffmpeg with the %s encoder", name)
	}
}

var canTranscode = sync.OnceValue(func() bool {
	return slices.ContainsFunc([]string{"libopenh264", "libx264"}, func(encoder string) bool {
		return exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc=d=0.2", "-c:v", encoder, "-f", "null", "-").Run() == nil
	})
})

// needTranscoding skips the test unless renditions can really be produced.
func needTranscoding(t *testing.T) {
	t.Helper()
	if !canTranscode() {
		t.Skip("no ffmpeg with a working H.264 encoder")
	}
}

// clip returns a one-second video, generated once per name and size. It avoids
// H.264, which many builds of ffmpeg cannot encode.
func clip(t *testing.T, name, size string) []byte {
	t.Helper()
	codec := "mpeg4"
	if filepath.Ext(name) == ".webm" {
		codec = "libvpx"
	}
	needEncoder(t, codec)
	clips.Lock()
	defer clips.Unlock()
	key := size + "-" + name
	if data, ok := clips.data[key]; ok {
		return data
	}
	if clips.dir == "" {
		dir, err := os.MkdirTemp("", "atomiser-clips")
		if err != nil {
			t.Fatal(err)
		}
		clips.dir = dir
	}
	path := filepath.Join(clips.dir, key)
	out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error",
		"-f", "lavfi", "-i", "testsrc=d=1:r=5:s="+size, "-f", "lavfi", "-i", "sine=d=1",
		"-c:v", codec, "-pix_fmt", "yuv420p", path).CombinedOutput()
	if err != nil {
		t.Fatalf("generating %s: %v\n%s", key, err, out)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	clips.data[key] = data
	return data
}

type field struct{ name, value string }

// post sends a multipart form whose fields keep their order. A field called
// "video" or "chunk" becomes a file.
func post(c *testutil.Client, path string, fields ...field) *testutil.Response {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for _, f := range fields {
		var w io.Writer
		if f.name == "video" || f.name == "chunk" {
			w, _ = mw.CreateFormFile(f.name, "clip.mp4")
		} else {
			w, _ = mw.CreateFormField(f.name)
		}
		_, _ = io.WriteString(w, f.value)
	}
	mw.Close()
	return c.Do("POST", path, mw.FormDataContentType(), &body)
}

func upload(c *testutil.Client, title string, data []byte) *testutil.Response {
	return post(c, "/upload", field{"csrf", c.CSRF()}, field{"title", title}, field{"video", string(data)})
}

type stored struct {
	id   int64
	uuid string
	dir  string
}

func createVideo(h *testutil.Harness, owner testutil.User, visibility, status string) stored {
	h.T.Helper()
	id := uuid.NewString()
	v := stored{uuid: id, dir: filepath.Join(h.Cfg.VideosDir(), id)}
	v.id = h.Exec("INSERT INTO videos (uuid, owner_id, title, visibility, status) VALUES (?, ?, 'Test Video', ?, ?)",
		id, owner.ID, visibility, status)
	return v
}

// addRendition stores a ready rendition and its file.
func addRendition(h *testutil.Harness, v stored, label, name string, height any) string {
	h.T.Helper()
	path := filepath.Join(v.dir, name)
	writeFile(h.T, path, "content of "+name)
	h.Exec("INSERT INTO video_renditions (video_id, label, height, file_path, status) VALUES (?, ?, ?, ?, 'ready')",
		v.id, label, height, path)
	return path
}

func writeFile(t testing.TB, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// files lists everything below the upload directory.
func files(h *testutil.Harness) []string {
	h.T.Helper()
	var found []string
	err := filepath.WalkDir(h.Cfg.UploadDir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			found = append(found, path)
		}
		return err
	})
	if err != nil {
		h.T.Fatal(err)
	}
	return found
}

// work runs the real worker pool until the newest job has the given status.
func work(h *testutil.Harness, status string) {
	h.T.Helper()
	pool := jobs.NewPool(h.Cfg, h.DB, slog.New(slog.DiscardHandler), jobs.Hooks{
		Transcode: h.App.Videos.Transcode, PurgeOriginal: h.App.Videos.PurgeOriginal, Ready: h.App.Notify.QueueNewVideo,
	})
	ctx, stop := context.WithCancel(context.Background())
	finished := make(chan struct{})
	go func() { _ = pool.Run(ctx); close(finished) }()
	// Waiting for Run also waits for the notification that follows a job.
	defer func() { stop(); <-finished }()
	eventually(h.T, func() bool { return jobStatus(h) == status })
}

func jobStatus(h *testutil.Harness) string {
	h.T.Helper()
	return h.Text("SELECT status FROM transcode_jobs ORDER BY id DESC LIMIT 1")
}

func eventually(t testing.TB, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
	}
}

func smallLimit(c *config.Config) { c.MaxUploadMB = 1 }

// task is what the pool passes on for a video, with a job that is never lost.
func task(h *testutil.Harness, v stored) jobs.Task {
	h.T.Helper()
	return jobs.Task{
		VideoID: v.id, UUID: v.uuid, RawPath: h.Text("SELECT COALESCE(raw_path, '') FROM videos WHERE id = ?", v.id),
		Commit: func(ctx context.Context, fn func(*sql.Tx) error) error { return db.InTx(ctx, h.DB, fn) },
	}
}

// failingFFmpeg puts an ffmpeg first in PATH that fails for outputs matching the
// shell pattern while the returned file exists, and is the real one otherwise.
func failingFFmpeg(t *testing.T, pattern string) (switchFile string) {
	t.Helper()
	real, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("no ffmpeg")
	}
	dir := t.TempDir()
	switchFile = filepath.Join(dir, "fail")
	script := fmt.Sprintf("#!/bin/bash\nif [[ -e %q && \"${@: -1}\" == %s ]]; then echo half > \"${@: -1}\"; echo 'No space left on device' >&2; exit 1; fi\nexec %q \"$@\"\n",
		switchFile, pattern, real)
	if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, switchFile, "")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return switchFile
}
