package jobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/OMG-Software/Atomiser/internal/config"
	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/security"
)

// pollInterval is how long an idle worker waits before looking again. Uploads
// are infrequent, so slow polling costs nothing and needs no message broker.
const pollInterval = 3 * time.Second

var errLeaseLost = errors.New("the job is owned by another worker")

// Task is one video to transcode.
type Task struct {
	VideoID       int64
	RawPath, UUID string
	// LastAttempt means that a failure is final, so that a partial result is
	// better than none.
	LastAttempt bool
	// Repair means that the video is being watched and only its pending
	// renditions are to be made. Everything else has to stay as it is.
	Repair bool
	// Commit runs fn in a transaction if this worker still owns the job, and fails
	// otherwise. A worker that was suspended can outlive its lease, so everything
	// the next owner relies on has to be changed inside fn: rows and files alike.
	Commit func(ctx context.Context, fn func(*sql.Tx) error) error
}

// Hooks is what the Pool needs from the rest of the application.
type Hooks struct {
	// Transcode returns nil only once the video is marked ready. Recording a
	// failure is left to the Pool.
	Transcode func(context.Context, Task) error
	// PurgeOriginal deletes the upload of a ready video if it is not needed.
	PurgeOriginal func(ctx context.Context, videoID int64)
	// Ready runs after a video became ready, but not after a repair. Its failure
	// never affects the job.
	Ready func(ctx context.Context, videoID int64) (int, error)
}

// Pool runs queued jobs.
type Pool struct {
	cfg   *config.Config
	db    *sql.DB
	log   *slog.Logger
	hooks Hooks
}

// NewPool returns a Pool.
func NewPool(cfg *config.Config, conn *sql.DB, log *slog.Logger, hooks Hooks) *Pool {
	return &Pool{cfg, conn, log, hooks}
}

// job is a claimed row. worker is unique to the claiming goroutine, not just to
// the process: two workers of one pool must not pass each other's ownership
// checks.
type job struct {
	id, videoID int64
	attempts    int
	worker      string
	repair      bool // see Task.Repair; known once the job runs
}

// Run recovers stranded jobs and works the queue until ctx is cancelled.
func (p *Pool) Run(ctx context.Context) error {
	host, _ := os.Hostname()
	process := fmt.Sprintf("%s:%d:%s", host, os.Getpid(), security.Token(6))

	p.recoverStranded(ctx)
	var wg sync.WaitGroup
	for i := range p.cfg.TranscodeConcurrency {
		wg.Go(func() { p.work(ctx, fmt.Sprintf("%s:%d", process, i+1)) })
	}
	// Keep looking, so that the job of a crashed process is recovered even if
	// this one never restarts.
	for sleep(ctx, p.cfg.TranscodeLease) {
		p.recoverStranded(ctx)
	}
	wg.Wait()
	return nil
}

func (p *Pool) recoverStranded(ctx context.Context) {
	n, err := requeueStranded(ctx, p.db)
	if err != nil && ctx.Err() == nil {
		p.log.Error("recovering stranded transcode jobs", "error", err)
	}
	if n > 0 {
		p.log.Info("requeued stranded transcode jobs", "count", n)
	}
}

func (p *Pool) work(ctx context.Context, worker string) {
	for ctx.Err() == nil {
		j, err := p.claim(ctx, worker)
		switch {
		case err == nil:
			p.log.Info("transcoding", "job", j.id, "video", j.videoID, "attempt", j.attempts)
			if err := p.run(ctx, j); err != nil {
				// The job stays running and is recovered when its lease expires.
				p.log.Error("transcode job not settled", "job", j.id, "error", err)
			}
			continue
		case !errors.Is(err, sql.ErrNoRows) && ctx.Err() == nil:
			p.log.Error("claiming a transcode job", "error", err)
		}
		sleep(ctx, pollInterval)
	}
}

// claim atomically takes the oldest queued job, or returns sql.ErrNoRows. The
// conditional UPDATE is the concurrency gate between workers.
func (p *Pool) claim(ctx context.Context, worker string) (job, error) {
	j := job{worker: worker}
	err := p.db.QueryRowContext(ctx, `
		UPDATE transcode_jobs
		SET status = 'running', started_at = ?, attempts = attempts + 1, worker_id = ?, lease_expires_at = ?
		WHERE status = 'queued'
		  AND id = (SELECT id FROM transcode_jobs WHERE status = 'queued' ORDER BY id LIMIT 1)
		RETURNING id, video_id, attempts`,
		db.Now(), worker, p.leaseDeadline()).Scan(&j.id, &j.videoID, &j.attempts)
	return j, err
}

func (p *Pool) leaseDeadline() string { return db.Stamp(time.Now().Add(p.cfg.TranscodeLease)) }

func (p *Pool) run(ctx context.Context, j job) error {
	// The outcome must be recorded even while shutting down.
	settleCtx := context.WithoutCancel(ctx)

	var uuid, status string
	var rawPath sql.NullString
	err := p.db.QueryRowContext(settleCtx, `
		SELECT uuid, status, raw_path, status = 'ready' AND EXISTS (
			SELECT 1 FROM video_renditions r WHERE r.video_id = v.id AND r.status = 'pending')
		FROM videos v WHERE id = ?`, j.videoID).
		Scan(&uuid, &status, &rawPath, &j.repair)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // the video was deleted, and its jobs with it
	}
	if err != nil {
		return err
	}
	if status == "ready" && !j.repair {
		// A previous owner died between finishing the video and the job. The
		// original may be gone by now, so running it again would fail.
		p.hooks.PurgeOriginal(settleCtx, j.videoID)
		return p.succeed(settleCtx, j)
	}
	if j.attempts > p.cfg.TranscodeMaxAttempts+1 {
		// Reached only when earlier attempts took the whole process down. There is
		// one to spare because the Python version also counted an attempt that its
		// own shutdown cut short.
		return p.fail(settleCtx, j, "processing was interrupted too many times")
	}
	if _, err := os.Stat(rawPath.String); errors.Is(err, fs.ErrNotExist) {
		// Retrying cannot bring the file back.
		return p.fail(settleCtx, j, "the original upload is no longer on disk")
	}

	jobCtx, cancel := context.WithCancelCause(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { p.heartbeat(jobCtx, j, cancel) })
	err = p.safeTranscode(jobCtx, Task{
		VideoID: j.videoID, RawPath: rawPath.String, UUID: uuid,
		LastAttempt: j.attempts >= p.cfg.TranscodeMaxAttempts,
		Repair:      j.repair,
		Commit:      func(ctx context.Context, fn func(*sql.Tx) error) error { return p.commit(ctx, j, fn) },
	})
	cancel(nil)
	wg.Wait()

	switch {
	case err == nil:
		p.hooks.PurgeOriginal(settleCtx, j.videoID)
		return p.succeed(settleCtx, j)
	case errors.Is(err, errLeaseLost), errors.Is(context.Cause(jobCtx), errLeaseLost):
		p.log.Warn("transcode abandoned", "job", j.id, "reason", errLeaseLost)
		return nil
	case ctx.Err() != nil:
		return p.release(settleCtx, j)
	case j.attempts < p.cfg.TranscodeMaxAttempts:
		p.log.Warn("transcode failed, will retry", "job", j.id, "attempt", j.attempts, "error", err)
		return p.requeue(settleCtx, j, err.Error())
	}
	return p.fail(settleCtx, j, err.Error())
}

// safeTranscode keeps a panic in one job from taking the site down.
func (p *Pool) safeTranscode(ctx context.Context, t Task) (err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("transcode panicked: %v", v)
		}
	}()
	return p.hooks.Transcode(ctx, t)
}

// commit implements Task.Commit. The transaction holds the write lock, so nobody
// can claim the job between the check and the end of fn.
func (p *Pool) commit(ctx context.Context, j job, fn func(*sql.Tx) error) error {
	return db.InTx(ctx, p.db, func(tx *sql.Tx) error {
		var id int64
		err := tx.QueryRowContext(ctx,
			"SELECT id FROM transcode_jobs WHERE id = ? AND status = 'running' AND worker_id = ?", j.id, j.worker).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return errLeaseLost
		}
		if err != nil {
			return err
		}
		return fn(tx)
	})
}

// heartbeat renews the job's lease until ctx is cancelled.
//
// An error must not end the loop. ffmpeg keeps running regardless, so giving up
// would let the lease lapse under a live job and another process would start
// the same transcode. Only a confirmed loss of ownership, which includes the
// video having been deleted, stops the work.
func (p *Pool) heartbeat(ctx context.Context, j job, abort context.CancelCauseFunc) {
	normal, afterError := p.cfg.TranscodeLease/3, p.cfg.TranscodeLease/10
	delay := normal
	for sleep(ctx, delay) {
		owned, err := p.renew(ctx, j, normal)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			p.log.Warn("lease renewal failed, retrying", "job", j.id, "error", err)
			delay = afterError
		case !owned:
			abort(errLeaseLost)
			return
		default:
			delay = normal
		}
	}
}

func (p *Pool) renew(ctx context.Context, j job, timeout time.Duration) (owned bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := p.db.ExecContext(ctx, `
		UPDATE transcode_jobs SET lease_expires_at = ?
		WHERE id = ? AND status = 'running' AND worker_id = ?`, p.leaseDeadline(), j.id, j.worker)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (p *Pool) succeed(ctx context.Context, j job) error {
	owned, err := p.settle(ctx, j, "ready",
		"status = 'done', finished_at = ?, last_error = NULL", db.Now())
	if err != nil || !owned || j.repair {
		return err
	}
	if _, err := p.hooks.Ready(ctx, j.videoID); err != nil {
		p.log.Error("queueing new-video notifications", "video", j.videoID, "error", err)
	}
	return nil
}

func (p *Pool) fail(ctx context.Context, j job, reason string) error {
	p.log.Error("transcode failed permanently", "job", j.id, "video", j.videoID, "error", reason)
	_, err := p.settle(ctx, j, "failed",
		"status = 'failed', finished_at = ?, last_error = ?", db.Now(), reason)
	return err
}

func (p *Pool) requeue(ctx context.Context, j job, reason string) error {
	_, err := p.settle(ctx, j, "uploading",
		"status = 'queued', started_at = NULL, worker_id = NULL, last_error = ?", reason)
	return err
}

// release hands an interrupted job back without counting the attempt.
func (p *Pool) release(ctx context.Context, j job) error {
	p.log.Info("transcode interrupted by shutdown, requeued", "job", j.id)
	_, err := p.settle(ctx, j, "uploading",
		"status = 'queued', started_at = NULL, worker_id = NULL, attempts = attempts - 1")
	return err
}

// settle ends this worker's ownership of a job and updates the video to match.
// It changes nothing and reports false if the job is no longer ours, so a
// worker that lost its lease cannot overwrite the new owner's state.
//
// A repair never changes the video, which stays ready whatever happens. If it
// fails for good, the missing qualities are marked as failed again.
func (p *Pool) settle(ctx context.Context, j job, videoStatus, set string, args ...any) (owned bool, err error) {
	err = db.InTx(ctx, p.db, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, "UPDATE transcode_jobs SET lease_expires_at = NULL, "+set+
			" WHERE id = ? AND status = 'running' AND worker_id = ?", append(args, j.id, j.worker)...)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		owned = true
		if j.repair {
			if videoStatus != "failed" {
				return nil
			}
			_, err := tx.ExecContext(ctx,
				"UPDATE video_renditions SET status = 'failed', size_bytes = 0 WHERE video_id = ? AND status = 'pending'", j.videoID)
			return err
		}
		return setVideoStatus(ctx, tx, j.videoID, videoStatus)
	})
	if err == nil && !owned {
		p.log.Warn("not recording transcode outcome", "job", j.id, "reason", errLeaseLost)
	}
	return owned && err == nil, err
}

// sleep waits for d and reports false if ctx was cancelled first.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
