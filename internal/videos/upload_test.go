package videos_test

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OMG-Software/Atomiser/internal/config"
	"github.com/OMG-Software/Atomiser/internal/roles"
	"github.com/OMG-Software/Atomiser/internal/testutil"
)

func member(t *testing.T, configure ...func(*config.Config)) (*testutil.Harness, *testutil.Client) {
	t.Helper()
	t.Parallel()
	h := testutil.New(t, configure...)
	return h, h.LoginAs(h.CreateUser("m@example.com", roles.Member))
}

func TestUploadPage(t *testing.T) {
	_, c := member(t, smallLimit)
	page := c.Get("/upload").Want(t, 200).Text
	csrf, file := strings.Index(page, `name="csrf"`), strings.Index(page, `name="video"`)
	if csrf < 0 || file < csrf || !strings.Contains(page, `data-max-upload-mb="1"`) {
		t.Error(page)
	}
}

func TestUploadAcceptsEveryFormat(t *testing.T) {
	for name, ext := range map[string]string{
		"a.mp4": ".mp4", "a.mov": ".mov", "a.webm": ".webm", "a.mkv": ".mkv", "a.m4v": ".mp4",
	} {
		t.Run(name, func(t *testing.T) {
			h, c := member(t)
			data := clip(t, name, "64x48")
			r := upload(c, " "+name+" ", data).Want(t, 303)
			id := strings.TrimPrefix(r.Header.Get("Location"), "/videos/")
			raw := h.Text("SELECT raw_path FROM videos WHERE uuid = ? AND title = ? AND raw_size_bytes = ? AND visibility = 'site'",
				id, name, len(data))
			if raw != filepath.Join(h.Cfg.RawDir(), id+ext) || !exists(raw) {
				t.Errorf("stored as %q", raw)
			}
			if jobStatus(h) != "queued" {
				t.Error("not queued")
			}
		})
	}
}

func TestUploadRejections(t *testing.T) {
	h, c := member(t, smallLimit)
	csrf := field{"csrf", c.CSRF()}
	title, video := field{"title", "x"}, field{"video", ftyp}
	big := ftyp + strings.Repeat("x", 1<<20)
	for name, tt := range map[string]struct {
		fields  []field
		want    int
		message string
	}{
		"no csrf":                {[]field{title, video}, 403, "Invalid CSRF"},
		"wrong csrf":             {[]field{{"csrf", "no"}, title, video}, 403, "Invalid CSRF"},
		"csrf after the file":    {[]field{title, video, csrf}, 403, "Invalid CSRF"},
		"no csrf and no file":    {[]field{title}, 403, "Invalid CSRF"},
		"no file":                {[]field{csrf, title}, 400, "choose a video"},
		"no title":               {[]field{csrf, video}, 400, "a title"},
		"blank title":            {[]field{csrf, {"title", " "}, video}, 400, "a title"},
		"long title":             {[]field{csrf, {"title", strings.Repeat("x", 201)}, video}, 400, "title is too long"},
		"long description":       {[]field{csrf, title, {"description", strings.Repeat("x", 5001)}, video}, 400, "description is too long"},
		"huge field":             {[]field{csrf, {"title", strings.Repeat("x", 100_000)}, video}, 400, "Malformed"},
		"not a video":            {[]field{csrf, title, {"video", "just text"}}, 400, "Unsupported video format"},
		"empty":                  {[]field{csrf, title, {"video", ""}}, 400, "Unsupported video format"},
		"slightly too large":     {[]field{csrf, title, {"video", big}}, 413, "Upload too large"},
		"larger than the margin": {[]field{csrf, title, {"video", big + big}}, 413, "Upload too large"},
	} {
		r := post(c, "/upload", tt.fields...)
		if r.StatusCode != tt.want || !strings.Contains(r.Text, tt.message) {
			t.Errorf("%s: %d, want %d with %q", name, r.StatusCode, tt.want, tt.message)
		}
	}
	c.Post("/upload", nil).Want(t, 400) // not multipart
	if left := files(h); len(left) > 0 || h.Int("SELECT COUNT(*) FROM videos") != 0 {
		t.Errorf("rejected uploads left %v", left)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestUploadLimitIsEnforcedWithoutContentLength(t *testing.T) {
	h, c := member(t, smallLimit)
	head := "--B\r\nContent-Disposition: form-data; name=\"csrf\"\r\n\r\n" + c.CSRF() +
		"\r\n--B\r\nContent-Disposition: form-data; name=\"title\"\r\n\r\nx" +
		"\r\n--B\r\nContent-Disposition: form-data; name=\"video\"; filename=\"a.mp4\"\r\n\r\n"
	send := func(body io.Reader) *testutil.Response {
		// Hiding the reader's type makes the client use chunked encoding.
		return c.Do("POST", "/upload", "multipart/form-data; boundary=B", struct{ io.Reader }{body})
	}
	send(io.MultiReader(strings.NewReader(head+ftyp), io.LimitReader(zeros{}, 1<<20), strings.NewReader("\r\n--B--\r\n"))).Want(t, 413)
	// The body stops before the closing boundary.
	send(strings.NewReader(head+ftyp)).Want(t, 400)
	if left := files(h); len(left) > 0 {
		t.Errorf("left %v", left)
	}
}

func TestUploadRejectsMoreThan1080p(t *testing.T) {
	h, c := member(t)
	if r := upload(c, "x", clip(t, "tall.mp4", "64x1082")).Want(t, 400); !strings.Contains(r.Text, "exceeds 1080p") {
		t.Error(r.Text)
	}
	upload(c, "x", clip(t, "ok.mp4", "64x1080")).Want(t, 303)
	if n := len(files(h)); n != 1 {
		t.Errorf("%d files stored, want 1", n)
	}
}

// chunkForm mirrors upload.js.
func chunkForm(c *testutil.Client, id string, index, chunkSize int, data string, override ...field) []field {
	total := (len(data) + chunkSize - 1) / chunkSize
	fields := []field{
		{"csrf", c.CSRF()}, {"upload_id", id}, {"index", strconv.Itoa(index)}, {"total", strconv.Itoa(total)},
		{"chunk_size", strconv.Itoa(chunkSize)}, {"total_size", strconv.Itoa(len(data))},
		{"filename", "clip.mp4"}, {"mime", "video/mp4"},
		{"title", "Chunked"}, {"description", "via chunks"}, {"visibility", "private"},
		{"chunk", data[index*chunkSize : min(len(data), (index+1)*chunkSize)]},
	}
	for _, o := range override {
		for i := range fields {
			if fields[i].name == o.name {
				fields[i].value = o.value
			}
		}
	}
	return fields
}

func complete(c *testutil.Client, id string) *testutil.Response {
	return post(c, "/upload/complete", field{"csrf", c.CSRF()}, field{"upload_id", id})
}

func TestChunkedUpload(t *testing.T) {
	h, c := member(t)
	data := ftyp + strings.Repeat("0123456789", 50)
	const id = "chunked-upload-1"
	size := len(data)/3 + 1

	for _, i := range []int{2, 0, 0} { // any order, and repeats are harmless
		post(c, "/upload/chunk", chunkForm(c, id, i, size, data)...).Want(t, 200)
	}
	if r := complete(c, id).Want(t, 400); !strings.Contains(r.Text, "Upload incomplete") {
		t.Error(r.Text)
	}
	var reply struct {
		OK              bool
		Index, Received int
	}
	post(c, "/upload/chunk", chunkForm(c, id, 1, size, data, field{"title", "ignored"})...).Want(t, 200).JSON(t, &reply)
	if !reply.OK || reply.Index != 1 || reply.Received != 3 {
		t.Errorf("%+v", reply)
	}
	var done struct{ UUID string }
	complete(c, id).Want(t, 200).JSON(t, &done)

	raw := h.Text("SELECT raw_path FROM videos WHERE uuid = ? AND title = 'Chunked' AND description = 'via chunks' AND visibility = 'private'", done.UUID)
	if got, err := os.ReadFile(raw); err != nil || string(got) != data {
		t.Errorf("assembled file differs: %v", err)
	}
	if jobStatus(h) != "queued" {
		t.Error("not queued")
	}
	if left := files(h); len(left) != 1 {
		t.Errorf("staging not cleaned: %v", left)
	}
	if r := complete(c, id).Want(t, 400); !strings.Contains(r.Text, "Upload session not found") {
		t.Error(r.Text)
	}
}

func TestChunkedUploadConcurrently(t *testing.T) {
	h, c := member(t)
	data := ftyp + strings.Repeat("0123456789", 100)
	var wg sync.WaitGroup
	for i := range (len(data) + 99) / 100 {
		form := chunkForm(c, "concurrent-1", i, 100, data)
		wg.Go(func() {
			if r := post(c, "/upload/chunk", form...); r.StatusCode != 200 {
				t.Errorf("chunk %d: %d", i, r.StatusCode)
			}
		})
	}
	wg.Wait()
	complete(c, "concurrent-1").Want(t, 200)
	if got, _ := os.ReadFile(h.Text("SELECT raw_path FROM videos")); string(got) != data {
		t.Error("assembled file differs")
	}
}

func TestChunkedUploadRejections(t *testing.T) {
	h, c := member(t, smallLimit)
	for name, tt := range map[string]struct {
		override []field
		want     int
	}{
		"csrf":              {[]field{{"csrf", "no"}}, 403},
		"id":                {[]field{{"upload_id", "../../etc/passwd"}}, 400},
		"negative index":    {[]field{{"index", "-1"}}, 400},
		"index too high":    {[]field{{"index", "1"}}, 400},
		"not a number":      {[]field{{"index", "x"}}, 400},
		"zero total":        {[]field{{"total", "0"}}, 400},
		"inconsistent":      {[]field{{"total", "2"}}, 400},
		"zero chunk size":   {[]field{{"chunk_size", "0"}}, 400},
		"huge chunk size":   {[]field{{"chunk_size", "9223372036854775807"}}, 400},
		"negative size":     {[]field{{"total_size", "-5"}}, 400},
		"empty file":        {[]field{{"total_size", "0"}}, 400},
		"too large":         {[]field{{"total_size", "2000000"}}, 413},
		"too many chunks":   {[]field{{"chunk_size", "1"}, {"total_size", "20000"}, {"total", "20000"}}, 400},
		"chunk too long":    {[]field{{"chunk", ftyp + "x"}}, 400},
		"chunk too short":   {[]field{{"chunk", ftyp[1:]}}, 400},
		"no title":          {[]field{{"title", " "}}, 400},
		"title too long":    {[]field{{"title", strings.Repeat("x", 201)}}, 400},
		"wrong first bytes": {[]field{{"chunk", strings.Repeat("x", len(ftyp))}}, 200},
	} {
		id := "reject-" + strings.ReplaceAll(name, " ", "-")
		r := post(c, "/upload/chunk", chunkForm(c, id, 0, 1000, ftyp, tt.override...)...)
		if r.StatusCode != tt.want {
			t.Errorf("%s: %d, want %d", name, r.StatusCode, tt.want)
		}
		if tt.want != 200 {
			complete(c, id).Want(t, 400)
		}
	}
	if r := complete(c, "reject-wrong-first-bytes").Want(t, 400); !strings.Contains(r.Text, `<p class="meta">Unsupported video format</p>`) {
		t.Error("upload.js cannot find the message in: " + r.Text)
	}
	if exists(filepath.Join(h.Cfg.StagingDir(), "reject-wrong-first-bytes.part")) {
		t.Error("a rejected file was kept")
	}
	post(c, "/upload/complete", field{"upload_id", "whatever-1"}).Want(t, 403)
	if h.Int("SELECT COUNT(*) FROM videos") != 0 {
		t.Error("a rejected upload was stored")
	}

	post(c, "/upload/chunk", chunkForm(c, "layout-change", 0, 20, ftyp)...).Want(t, 200)
	post(c, "/upload/chunk", chunkForm(c, "layout-change", 1, 14, ftyp)...).Want(t, 400)
}

func TestStagedUploadBelongsToItsOwner(t *testing.T) {
	h, c := member(t)
	other := h.LoginAs(h.CreateUser("other@example.com", roles.Admin))
	const id = "belongs-to-m"
	const message = `<p class="meta">Upload session not found</p>`
	post(c, "/upload/chunk", chunkForm(c, id, 0, 20, ftyp)...).Want(t, 200)

	for name, r := range map[string]*testutil.Response{
		"unknown": complete(other, "unknown-upload"),
		"foreign": complete(other, id),
		"append":  post(other, "/upload/chunk", chunkForm(other, id, 1, 20, ftyp)...),
	} {
		if r.StatusCode != 400 || !strings.Contains(r.Text, message) {
			t.Errorf("%s: %d %s", name, r.StatusCode, r.Text)
		}
	}
	post(c, "/upload/chunk", chunkForm(c, id, 1, 20, ftyp)...).Want(t, 200)
	complete(c, id).Want(t, 200)
	if h.Text("SELECT u.email FROM videos v JOIN users u ON u.id = v.owner_id") != "m@example.com" {
		t.Error("wrong owner")
	}
}

// An upload begun before the Go port can be finished after it.
func TestStagedUploadFromPython(t *testing.T) {
	h, c := member(t)
	base := filepath.Join(h.Cfg.StagingDir(), "python-upload")
	writeFile(t, base+".part", ftyp)
	writeFile(t, base+".meta", fmt.Sprintf(`{"total": 1, "chunk_size": 52428800, "total_size": %d, "received": [0],
		"title": "Old", "description": "", "visibility": "site", "filename": "a.mp4", "mime": "video/mp4", "owner_id": %d}`,
		len(ftyp), h.Int("SELECT id FROM users")))
	complete(c, "python-upload").Want(t, 200)
	if h.Text("SELECT title FROM videos") != "Old" {
		t.Error("details lost")
	}
}

func TestAbandonedUploadsAreRemoved(t *testing.T) {
	h, c := member(t)
	old := time.Now().Add(-7 * time.Hour)
	for _, name := range []string{"old-upload.part", "old-upload.meta", "new-upload.part", "new-upload.meta"} {
		path := filepath.Join(h.Cfg.StagingDir(), name)
		writeFile(t, path, "x")
		if strings.HasPrefix(name, "old") {
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	upload(c, "x", []byte(ftyp)).Want(t, 303)
	for name, want := range map[string]bool{"old-upload.part": false, "old-upload.meta": false, "new-upload.part": true, "new-upload.meta": true} {
		if exists(filepath.Join(h.Cfg.StagingDir(), name)) != want {
			t.Errorf("%s: want exists = %v", name, want)
		}
	}
}

// Hours of uploading must not be lost to a moment without disk space.
func TestCompletingCanBeRepeatedAfterAnError(t *testing.T) {
	h, c := member(t)
	post(c, "/upload/chunk", chunkForm(c, "upload-0001", 0, len(ftyp), ftyp)...).Want(t, 200)
	h.Exec("CREATE TRIGGER full BEFORE INSERT ON videos BEGIN SELECT RAISE(ABORT, 'disk full'); END")
	complete(c, "upload-0001").Want(t, 500)
	h.Exec("DROP TRIGGER full")
	complete(c, "upload-0001").Want(t, 200)
	upload(c, "x", []byte(ftyp)).Want(t, 303)
	if n := len(files(h)); n != 2 {
		t.Errorf("%d files for two videos: %v", n, files(h))
	}
}

func TestOldUploadCanBeResumed(t *testing.T) {
	h, c := member(t)
	data := ftyp + ftyp
	post(c, "/upload/chunk", chunkForm(c, "upload-0001", 0, len(ftyp), data)...).Want(t, 200)
	old := time.Now().Add(-7 * time.Hour)
	for _, path := range files(h) {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	post(c, "/upload/chunk", chunkForm(c, "upload-0001", 1, len(ftyp), data)...).Want(t, 200)
	complete(c, "upload-0001").Want(t, 200)
}

func TestDamagedSessionStartsAgain(t *testing.T) {
	h, c := member(t)
	writeFile(t, filepath.Join(h.Cfg.StagingDir(), "upload-0001.meta"), `{"owner_id": 1, "tot`)
	complete(c, "upload-0001").Want(t, 400)
	post(c, "/upload/chunk", chunkForm(c, "upload-0001", 0, len(ftyp), ftyp)...).Want(t, 200)
	complete(c, "upload-0001").Want(t, 200)
}

func TestTruncatedUploadIsNotAccepted(t *testing.T) {
	h, c := member(t)
	data := ftyp + "the rest"
	post(c, "/upload/chunk", chunkForm(c, "upload-0001", 0, len(data), data)...).Want(t, 200)
	if err := os.Truncate(filepath.Join(h.Cfg.StagingDir(), "upload-0001.part"), int64(len(ftyp))); err != nil {
		t.Fatal(err)
	}
	complete(c, "upload-0001").Want(t, 400)
}
