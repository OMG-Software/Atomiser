package jobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OMG-Software/Atomiser/internal/config"
	"github.com/OMG-Software/Atomiser/internal/db"
)

type fixture struct {
	t        *testing.T
	db       *sql.DB
	cfg      *config.Config
	raw      string
	notified atomic.Int32
	purged   atomic.Int32
}

func setup(t *testing.T) *fixture {
	t.Helper()
	t.Parallel()
	dir := t.TempDir()
	cfg, err := config.FromLookup(func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatal(err)
	}
	conn, err := db.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := db.Migrate(t.Context(), conn); err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, db: conn, cfg: cfg, raw: filepath.Join(dir, "raw.mp4")}
	if err := os.WriteFile(f.raw, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.exec("INSERT INTO users (email, password_hash, role) VALUES ('m@example.com', 'x', 'member')")
	return f
}

func (f *fixture) exec(query string, args ...any) int64 {
	f.t.Helper()
	res, err := f.db.Exec(query, args...)
	if err != nil {
		f.t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func (f *fixture) video(status string) int64 {
	f.t.Helper()
	return f.exec("INSERT INTO videos (uuid, owner_id, title, status, raw_path) VALUES (lower(hex(randomblob(8))), 1, 'v', ?, ?)",
		status, f.raw)
}

func (f *fixture) enqueue(videoID int64) int64 {
	f.t.Helper()
	id, err := Enqueue(f.t.Context(), f.db, videoID)
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *fixture) pool(transcode func(context.Context, Task) error) *Pool {
	return NewPool(f.cfg, f.db, slog.New(slog.NewTextHandler(io.Discard, nil)), Hooks{
		Transcode:     transcode,
		PurgeOriginal: func(context.Context, int64) { f.purged.Add(1) },
		Ready:         func(context.Context, int64) (int, error) { f.notified.Add(1); return 0, errors.New("mail is down") },
	})
}

// marksReady behaves like a successful transcode.
func (f *fixture) marksReady(ctx context.Context, t Task) error {
	return t.Commit(ctx, func(tx *sql.Tx) error { return setVideoStatus(ctx, tx, t.VideoID, "ready") })
}

func (f *fixture) claim(p *Pool, worker string) job {
	f.t.Helper()
	j, err := p.claim(f.t.Context(), worker)
	if err != nil {
		f.t.Fatal(err)
	}
	return j
}

func (f *fixture) run(p *Pool, j job) {
	f.t.Helper()
	if err := p.run(f.t.Context(), j); err != nil {
		f.t.Fatal(err)
	}
}

// state summarises the newest job and its video, e.g. "queued/uploading/1".
func (f *fixture) state() string {
	f.t.Helper()
	var job, video string
	var attempts int
	err := f.db.QueryRow(`SELECT j.status, v.status, j.attempts FROM transcode_jobs j
		JOIN videos v ON v.id = j.video_id ORDER BY j.id DESC LIMIT 1`).Scan(&job, &video, &attempts)
	if err != nil {
		f.t.Fatal(err)
	}
	return fmt.Sprintf("%s/%s/%d", job, video, attempts)
}

func (f *fixture) want(state string) {
	f.t.Helper()
	if got := f.state(); got != state {
		f.t.Fatalf("job/video/attempts = %s, want %s", got, state)
	}
}

func (f *fixture) lastError() string {
	var s sql.NullString
	if err := f.db.QueryRow("SELECT last_error FROM transcode_jobs ORDER BY id DESC LIMIT 1").Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return s.String
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting: %s", what)
		}
	}
}

func TestClaimIsExclusiveAndLeased(t *testing.T) {
	f := setup(t)
	p := f.pool(nil)
	if _, err := p.claim(t.Context(), "a"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("empty queue: %v", err)
	}
	for range 5 {
		f.enqueue(f.video("uploading"))
	}
	results := make(chan int64)
	for i := range 10 {
		go func() {
			j, err := p.claim(t.Context(), fmt.Sprint(i))
			if err != nil {
				j.id = 0
			}
			results <- j.id
		}()
	}
	seen := map[int64]int{}
	for range 10 {
		seen[<-results]++
	}
	if len(seen) != 6 || seen[0] != 5 {
		t.Fatalf("claims by job id = %v, want five jobs once each", seen)
	}
	var leased int
	err := f.db.QueryRow(`SELECT COUNT(*) FROM transcode_jobs WHERE status = 'running' AND attempts = 1
		AND worker_id IS NOT NULL AND lease_expires_at > ?`, db.Now()).Scan(&leased)
	if err != nil || leased != 5 {
		t.Fatalf("leased = %d, %v", leased, err)
	}
}

func TestRequeueStranded(t *testing.T) {
	past, future := db.Stamp(time.Now().Add(-time.Second)), db.Stamp(time.Now().Add(time.Minute))
	tests := []struct {
		name, videoStatus, jobStatus string
		lease                        any
		want                         int64
	}{
		{"expired lease", "processing", "running", past, 1},
		{"no lease", "processing", "running", nil, 1},
		{"live lease", "processing", "running", future, 0},
		{"no job", "uploading", "", nil, 1},
		{"finished job only", "processing", "done", nil, 1},
		{"already queued", "uploading", "queued", nil, 0},
		{"ready video", "ready", "", nil, 0},
		{"failed video", "failed", "failed", nil, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := setup(t)
			id := f.video(tt.videoStatus)
			if tt.jobStatus != "" {
				f.exec("INSERT INTO transcode_jobs (video_id, status, worker_id, lease_expires_at) VALUES (?, ?, 'x', ?)",
					id, tt.jobStatus, tt.lease)
			}
			got, err := requeueStranded(t.Context(), f.db)
			if err != nil || got != tt.want {
				t.Fatalf("requeued %d, %v; want %d", got, err, tt.want)
			}
		})
	}
}

func TestRetry(t *testing.T) {
	f := setup(t)
	id := f.video("failed")
	f.exec("INSERT INTO video_renditions (video_id, label, file_path, status) VALUES (?, '720p', 'a.mp4', 'failed')", id)
	if ok, err := Retry(t.Context(), f.db, id); !ok || err != nil {
		t.Fatalf("Retry = %v, %v", ok, err)
	}
	f.want("queued/uploading/0")
	var rows int
	if err := f.db.QueryRow("SELECT COUNT(*) FROM video_renditions").Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("old renditions left: %d, %v", rows, err)
	}
	if ok, err := Retry(t.Context(), f.db, id); ok || err != nil {
		t.Fatalf("second Retry = %v, %v; want false", ok, err)
	}
}

// incomplete adds a video that is being watched without its 720p quality.
func (f *fixture) incomplete() int64 {
	f.t.Helper()
	id := f.video("ready")
	f.exec(`INSERT INTO video_renditions (video_id, label, file_path, status) VALUES
		(?1, '720p', 'a.mp4', 'failed'), (?1, '480p', 'b.mp4', 'ready')`, id)
	return id
}

func (f *fixture) renditions() string {
	f.t.Helper()
	var s sql.NullString
	err := f.db.QueryRow("SELECT group_concat(label || ':' || status, ' ') FROM (SELECT * FROM video_renditions ORDER BY id)").Scan(&s)
	if err != nil {
		f.t.Fatal(err)
	}
	return s.String
}

func (f *fixture) retry(id int64) {
	f.t.Helper()
	if ok, err := Retry(f.t.Context(), f.db, id); !ok || err != nil {
		f.t.Fatalf("Retry = %v, %v", ok, err)
	}
}

func TestRetryOfAPlayableVideoQueuesOnlyWhatFailed(t *testing.T) {
	f := setup(t)
	id := f.incomplete()
	// One row per attempt, as older releases left them.
	f.exec(`INSERT INTO video_renditions (video_id, label, file_path, status) VALUES
		(?1, '480p', 'b.mp4', 'failed'), (?1, '360p', 'c.mp4', 'pending'), (?1, '360p', 'c.mp4', 'ready')`, id)
	f.retry(id)
	f.want("queued/ready/0")
	if got := f.renditions(); got != "720p:pending 480p:ready 480p:failed 360p:ready" {
		t.Errorf("renditions = %s", got)
	}
	if ok, err := Retry(t.Context(), f.db, id); ok || err != nil {
		t.Errorf("second Retry = %v, %v; want false", ok, err)
	}
}

func TestNothingToRetry(t *testing.T) {
	f := setup(t)
	id := f.incomplete()
	f.exec("UPDATE video_renditions SET status = 'ready'")
	if ok, err := Retry(t.Context(), f.db, id); ok || !errors.Is(err, ErrNothingToRetry) {
		t.Fatalf("Retry = %v, %v", ok, err)
	}
	var n int
	if err := f.db.QueryRow("SELECT COUNT(*) FROM transcode_jobs").Scan(&n); err != nil || n != 0 {
		t.Errorf("%d jobs, %v", n, err)
	}
}

func TestRepair(t *testing.T) {
	f := setup(t)
	f.retry(f.incomplete())
	p := f.pool(func(ctx context.Context, task Task) error {
		if !task.Repair {
			t.Error("not told that this is a repair")
		}
		f.want("running/ready/1")
		return task.Commit(ctx, func(tx *sql.Tx) error {
			_, err := tx.Exec("UPDATE video_renditions SET status = 'ready'")
			return err
		})
	})
	f.run(p, f.claim(p, "a"))
	f.want("done/ready/1")
	if f.purged.Load() != 1 {
		t.Error("the original is not needed any more")
	}
	if f.notified.Load() != 0 {
		t.Error("members were told about a video that is not new")
	}
}

// Whatever happens to a repair, the video can still be watched, and an admin can
// try again.
func TestFailedRepairKeepsTheVideo(t *testing.T) {
	boom := func(context.Context, Task) error { return errors.New("boom") }
	for name, tc := range map[string]struct {
		prepare   string
		transcode func(context.Context, Task) error
		states    []string
	}{
		"every attempt fails":  {"SELECT 1", boom, []string{"queued/ready/1", "failed/ready/2"}},
		"original is missing":  {"UPDATE videos SET raw_path = '/nonexistent/raw.mp4'", nil, []string{"failed/ready/1"}},
		"process keeps dying":  {"UPDATE transcode_jobs SET attempts = 3", nil, []string{"failed/ready/4"}},
		"transcode has panics": {"SELECT 1", func(context.Context, Task) error { panic("boom") }, []string{"queued/ready/1", "failed/ready/2"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			f.cfg.TranscodeMaxAttempts = 2
			id := f.incomplete()
			f.retry(id)
			f.exec(tc.prepare)
			p := f.pool(tc.transcode)
			for i, want := range tc.states {
				f.run(p, f.claim(p, "a"))
				f.want(want)
				rows := "720p:pending 480p:ready"
				if i == len(tc.states)-1 {
					rows = "720p:failed 480p:ready"
				}
				if got := f.renditions(); got != rows {
					t.Fatalf("after %s: renditions = %s", want, got)
				}
			}
			f.retry(id)
		})
	}
}

func TestInterruptedRepairGoesOn(t *testing.T) {
	f := setup(t)
	f.retry(f.incomplete())
	ctx, stop := context.WithCancel(t.Context())
	p := f.pool(func(ctx context.Context, _ Task) error { stop(); <-ctx.Done(); return ctx.Err() })
	if err := p.run(ctx, f.claim(p, "a")); err != nil {
		t.Fatal(err)
	}
	f.want("queued/ready/0")

	// The process dies without a chance to record anything.
	f.claim(p, "a")
	f.exec("UPDATE transcode_jobs SET lease_expires_at = '2000-01-01 00:00:00'")
	if n, err := requeueStranded(t.Context(), f.db); n != 1 || err != nil {
		t.Fatalf("requeued %d, %v", n, err)
	}
	f.want("queued/ready/1")
	if got := f.renditions(); got != "720p:pending 480p:ready" {
		t.Errorf("renditions = %s", got)
	}
}

func TestSuccessNotifiesAndSurvivesNotificationFailure(t *testing.T) {
	f := setup(t)
	f.enqueue(f.video("uploading"))
	p := f.pool(f.marksReady)
	f.run(p, f.claim(p, "a"))
	f.want("done/ready/1")
	if f.notified.Load() != 1 {
		t.Fatalf("notified %d times", f.notified.Load())
	}
}

func TestFailureRetriesThenGivesUp(t *testing.T) {
	f := setup(t)
	f.cfg.TranscodeMaxAttempts = 3
	f.enqueue(f.video("uploading"))
	calls := 0
	p := f.pool(func(context.Context, Task) error {
		calls++
		if calls == 2 {
			panic("boom")
		}
		return errors.New("boom")
	})
	for _, want := range []string{"queued/uploading/1", "queued/uploading/2", "failed/failed/3"} {
		f.run(p, f.claim(p, "a"))
		f.want(want)
		if !strings.Contains(f.lastError(), "boom") {
			t.Fatalf("last_error = %q", f.lastError())
		}
	}
}

func TestMissingOriginalFailsAtOnce(t *testing.T) {
	for name, raw := range map[string]any{"purged": nil, "empty": "", "deleted": "/nonexistent/raw.mp4"} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			id := f.video("uploading")
			f.exec("UPDATE videos SET raw_path = ? WHERE id = ?", raw, id)
			f.enqueue(id)
			p := f.pool(nil)
			f.run(p, f.claim(p, "a"))
			f.want("failed/failed/1")
			if !strings.Contains(f.lastError(), "no longer on disk") {
				t.Fatalf("last_error = %q", f.lastError())
			}
		})
	}
}

// A crash between finishing the video and finishing the job must not turn a
// playable video into a failed one just because its original has been purged.
func TestReadyVideoIsNotTranscodedAgain(t *testing.T) {
	f := setup(t)
	id := f.video("ready")
	f.exec("UPDATE videos SET raw_path = NULL WHERE id = ?", id)
	f.enqueue(id)
	p := f.pool(nil)
	f.run(p, f.claim(p, "a"))
	f.want("done/ready/1")
	if f.purged.Load() != 1 {
		t.Fatal("the previous owner may have died before deleting the original")
	}
}

func TestJobThatKeepsKillingTheProcessIsAbandoned(t *testing.T) {
	f := setup(t)
	job := f.enqueue(f.video("uploading"))
	f.exec("UPDATE transcode_jobs SET attempts = ? WHERE id = ?", f.cfg.TranscodeMaxAttempts+1, job)
	p := f.pool(nil)
	f.run(p, f.claim(p, "a"))
	f.want(fmt.Sprintf("failed/failed/%d", f.cfg.TranscodeMaxAttempts+2))
}

// The Python version counted an attempt that its own shutdown cut short, which an
// upgrade is bound to cause.
func TestJobStoppedByTheUpgradeGetsItsLastAttempt(t *testing.T) {
	f := setup(t)
	job := f.enqueue(f.video("uploading"))
	f.exec("UPDATE transcode_jobs SET attempts = ? WHERE id = ?", f.cfg.TranscodeMaxAttempts, job)
	p := f.pool(func(ctx context.Context, task Task) error {
		if !task.LastAttempt {
			t.Error("not told that this is the last attempt")
		}
		return f.marksReady(ctx, task)
	})
	f.run(p, f.claim(p, "a"))
	f.want(fmt.Sprintf("done/ready/%d", f.cfg.TranscodeMaxAttempts+1))
}

// A suspended worker can outlive its lease without noticing. Its result must not
// touch what the new owner is doing.
func TestCommitNeedsTheJob(t *testing.T) {
	f := setup(t)
	f.enqueue(f.video("processing"))
	p := f.pool(func(ctx context.Context, task Task) error {
		f.exec("UPDATE transcode_jobs SET worker_id = 'b'")
		return f.marksReady(ctx, task)
	})
	f.run(p, f.claim(p, "a"))
	f.want("running/processing/1")
	if f.purged.Load() != 0 || f.notified.Load() != 0 {
		t.Fatal("a worker that lost its job acted on the video")
	}
}

func TestShutdownDoesNotCountAsAnAttempt(t *testing.T) {
	f := setup(t)
	f.cfg.TranscodeMaxAttempts = 1
	f.enqueue(f.video("uploading"))
	started := make(chan struct{})
	p := f.pool(func(ctx context.Context, _ Task) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	})
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error)
	go func() { done <- p.Run(ctx) }()
	<-started
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	f.want("queued/uploading/0")
}

func TestRunRecoversJobsWhileRunning(t *testing.T) {
	f := setup(t)
	f.cfg.TranscodeLease = 50 * time.Millisecond
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	done := make(chan error)
	p := f.pool(f.marksReady)
	go func() { done <- p.Run(ctx) }()

	// Another process dies after this one has started.
	id := f.video("processing")
	f.exec("INSERT INTO transcode_jobs (video_id, status, attempts, worker_id, lease_expires_at) VALUES (?, 'running', 1, 'dead', ?)",
		id, db.Stamp(time.Now().Add(100*time.Millisecond)))
	eventually(t, "the job to finish", func() bool { return f.state() == "done/ready/2" })
	stop()
	<-done
}

func TestHeartbeatRetriesAfterErrors(t *testing.T) {
	f := setup(t)
	f.cfg.TranscodeLease = 100 * time.Millisecond
	id := f.enqueue(f.video("uploading"))
	p := f.pool(nil)
	j := f.claim(p, "a")
	// Every renewal fails while this trigger exists.
	f.exec("CREATE TRIGGER broken BEFORE UPDATE ON transcode_jobs BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END")

	ctx, cancel := context.WithCancelCause(t.Context())
	done := make(chan struct{})
	go func() { p.heartbeat(ctx, j, cancel); close(done) }()
	time.Sleep(3 * f.cfg.TranscodeLease)
	select {
	case <-done:
		t.Fatal("heartbeat gave up")
	default:
	}
	if ctx.Err() != nil {
		t.Fatal("an unconfirmed loss aborted the transcode")
	}
	f.exec("DROP TRIGGER broken")
	eventually(t, "the lease to be renewed", func() bool {
		var n int
		err := f.db.QueryRow("SELECT COUNT(*) FROM transcode_jobs WHERE id = ? AND lease_expires_at > ?", id, db.Now()).Scan(&n)
		return err == nil && n == 1
	})
	cancel(nil)
	<-done
}

// Losing the job, whether to another worker or because the video was deleted,
// stops the transcode and leaves the new state alone.
func TestLostJobIsAborted(t *testing.T) {
	for name, takeAway := range map[string]string{
		"taken over": "UPDATE transcode_jobs SET worker_id = 'b'",
		"requeued":   "UPDATE transcode_jobs SET worker_id = NULL, status = 'queued'",
		"deleted":    "DELETE FROM videos",
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			f.cfg.TranscodeLease = 60 * time.Millisecond
			f.enqueue(f.video("processing"))
			p := f.pool(func(ctx context.Context, _ Task) error {
				f.exec(takeAway)
				<-ctx.Done()
				return ctx.Err()
			})
			f.run(p, f.claim(p, "a"))
			switch name {
			case "taken over":
				f.want("running/processing/1")
			case "requeued":
				f.want("queued/processing/1")
			}
		})
	}
}

func TestSettlingIsScopedToTheOwner(t *testing.T) {
	f := setup(t)
	f.enqueue(f.video("processing"))
	p := f.pool(nil)
	j := f.claim(p, "a")
	f.exec("UPDATE transcode_jobs SET worker_id = 'b'")
	for name, settle := range map[string]func() error{
		"succeed": func() error { return p.succeed(t.Context(), j) },
		"fail":    func() error { return p.fail(t.Context(), j, "x") },
		"requeue": func() error { return p.requeue(t.Context(), j, "x") },
		"release": func() error { return p.release(t.Context(), j) },
	} {
		if err := settle(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		f.want("running/processing/1")
	}
	if f.notified.Load() != 0 {
		t.Fatal("a worker that lost its job announced the video")
	}
}
