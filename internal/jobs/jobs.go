// Package jobs is the durable transcode queue and its worker pool.
//
// An upload inserts a row into transcode_jobs and returns. Workers claim jobs
// one at a time, so concurrency is bounded and a job that dies with its process
// is picked up again once its lease expires.
package jobs

import (
	"context"
	"database/sql"

	"github.com/OMG-Software/Atomiser/internal/db"
)

// Enqueue queues a video for transcoding and returns the job id.
func Enqueue(ctx context.Context, q db.Querier, videoID int64) (int64, error) {
	res, err := q.ExecContext(ctx,
		"INSERT INTO transcode_jobs (video_id, status, created_at) VALUES (?, 'queued', ?)", videoID, db.Now())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// Retry processes a video again. It reports false if work is already pending.
func Retry(ctx context.Context, conn *sql.DB, videoID int64) (bool, error) {
	queued := false
	err := db.InTx(ctx, conn, func(tx *sql.Tx) error {
		var pending int
		err := tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM transcode_jobs WHERE video_id = ? AND status IN ('queued', 'running')", videoID).
			Scan(&pending)
		if err != nil || pending > 0 {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM video_renditions WHERE video_id = ?", videoID); err != nil {
			return err
		}
		if err := setVideoStatus(ctx, tx, videoID, "uploading"); err != nil {
			return err
		}
		_, err = Enqueue(ctx, tx, videoID)
		queued = err == nil
		return err
	})
	return queued && err == nil, err
}

// requeueStranded recovers work that nobody is doing: jobs whose worker died,
// and unfinished videos with no job at all. It returns how many it found.
//
// Only an expired lease is reclaimed. A live worker renews its lease, so
// resetting every running row would hand out a job that another process is
// still transcoding, and both would write the same files.
func requeueStranded(ctx context.Context, conn *sql.DB) (int64, error) {
	var total int64
	err := db.InTx(ctx, conn, func(tx *sql.Tx) error {
		for _, q := range []string{`
			UPDATE transcode_jobs
			SET status = 'queued', started_at = NULL, worker_id = NULL, lease_expires_at = NULL
			WHERE status = 'running' AND (lease_expires_at IS NULL OR lease_expires_at < ?)`, `
			INSERT INTO transcode_jobs (video_id, status, created_at)
			SELECT v.id, 'queued', ? FROM videos v
			WHERE v.status IN ('uploading', 'processing') AND NOT EXISTS (
				SELECT 1 FROM transcode_jobs j WHERE j.video_id = v.id AND j.status IN ('queued', 'running'))`,
		} {
			res, err := tx.ExecContext(ctx, q, db.Now())
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			total += n
		}
		return nil
	})
	return total, err
}

func setVideoStatus(ctx context.Context, q db.Querier, videoID int64, status string) error {
	_, err := q.ExecContext(ctx, "UPDATE videos SET status = ? WHERE id = ?", status, videoID)
	return err
}
