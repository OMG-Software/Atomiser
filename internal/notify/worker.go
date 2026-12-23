package notify

import (
	"cmp"
	"context"
	"database/sql"
	"slices"
	"sync"
	"time"

	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/mail"
)

// Run recovers stranded messages and drains the queue until ctx is cancelled.
func (s *Service) Run(ctx context.Context) error {
	cfg, log := s.env.Cfg, s.env.Log
	if cfg.NotifyNewVideos && s.mailer.Enabled() && !s.mailer.LinksAvailable() {
		log.Warn("NOTIFY_NEW_VIDEOS is on and SMTP is configured, but SITE_URL is unset. " +
			"Notification links cannot be built, so no notifications will be sent.")
	}
	log.Info("started email queue worker", "worker", s.workerID)

	var lastHousekeeping time.Time
	for ctx.Err() == nil {
		if time.Since(lastHousekeeping) >= cfg.EmailLease {
			s.housekeeping(ctx)
			lastHousekeeping = time.Now()
		}
		if s.mailer.Enabled() {
			batch, err := s.claim(ctx)
			if err != nil {
				log.Error("claiming queued email failed", "error", err)
			}
			if len(batch) > 0 {
				s.deliver(ctx, batch)
				continue // there may be more
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(cfg.EmailPoll):
		}
	}
	return nil
}

// housekeeping requeues messages whose worker died and drops old finished ones.
//
// Only expired leases are reclaimed. Another process may be sending a batch
// right now, and taking it over would deliver every message in it twice.
func (s *Service) housekeeping(ctx context.Context) {
	now := time.Now()
	res, err := s.env.DB.ExecContext(ctx, `
		UPDATE email_queue SET status = 'queued', worker_id = NULL, lease_expires_at = NULL
		WHERE status = 'sending' AND (lease_expires_at IS NULL OR lease_expires_at < ?)`, db.Stamp(now))
	if err != nil {
		s.env.Log.Error("requeueing stranded email failed", "error", err)
	} else if n, _ := res.RowsAffected(); n > 0 {
		s.env.Log.Info("requeued email left in flight by a stopped worker", "count", n)
	}
	_, err = s.env.DB.ExecContext(ctx,
		"DELETE FROM email_queue WHERE status IN ('sent', 'failed') AND created_at < ?",
		db.Stamp(now.AddDate(0, 0, -s.env.Cfg.EmailRetentionDays)))
	if err != nil {
		s.env.Log.Error("pruning the email queue failed", "error", err)
	}
}

type queued struct {
	id, attempts int64
	bulk         bool
	msg          mail.Message
}

// claim takes a lease on up to EmailBatchSize due messages. The single
// conditional UPDATE is the gate against other workers, and it returns exactly
// the rows this worker won. Transactional mail goes first, so a large fan-out
// cannot leave someone waiting for a password reset.
func (s *Service) claim(ctx context.Context) ([]queued, error) {
	// Not cancellable: a claim that commits but is not returned would strand its
	// messages until the lease runs out.
	ctx = context.WithoutCancel(ctx)
	rows, err := s.env.DB.QueryContext(ctx, `
		UPDATE email_queue
		SET status = 'sending', attempts = attempts + 1, worker_id = ?, lease_expires_at = ?
		WHERE status = 'queued' AND id IN (
			SELECT id FROM email_queue WHERE status = 'queued' AND scheduled_for <= ?
			ORDER BY kind = ?, id LIMIT ?)
		RETURNING id, attempts, kind = ?, to_address, subject, body,
			(SELECT notify_token FROM users WHERE users.id = email_queue.user_id)`,
		s.workerID, s.leaseDeadline(), db.Now(), kindNewVideo, s.env.Cfg.EmailBatchSize, kindNewVideo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var batch []queued
	for rows.Next() {
		var q queued
		var token sql.NullString
		if err := rows.Scan(&q.id, &q.attempts, &q.bulk, &q.msg.To, &q.msg.Subject, &q.msg.Body, &token); err != nil {
			return nil, err
		}
		// Offering to unsubscribe from a password reset would be meaningless, and
		// taking the offer would turn off something else.
		if q.bulk && token.String != "" && s.mailer.LinksAvailable() {
			if q.msg.UnsubscribeURL, err = s.unsubscribeURL(token.String); err != nil {
				return nil, err
			}
		}
		batch = append(batch, q)
	}
	// RETURNING yields rows in no particular order.
	slices.SortFunc(batch, func(a, b queued) int {
		if a.bulk != b.bulk {
			if a.bulk {
				return 1
			}
			return -1
		}
		return cmp.Compare(a.id, b.id)
	})
	return batch, rows.Err()
}

func (s *Service) leaseDeadline() string { return db.Stamp(time.Now().Add(s.env.Cfg.EmailLease)) }

// deliver sends a claimed batch and records each result.
func (s *Service) deliver(ctx context.Context, batch []queued) {
	// Results are recorded even during shutdown. A message the server took but
	// we did not mark as sent would be delivered again after the restart.
	recordCtx := context.WithoutCancel(ctx)

	msgs := make([]mail.Message, len(batch))
	for i, q := range batch {
		msgs[i] = q.msg
	}
	release := s.keepLease(recordCtx)
	failures := s.mailer.SendBatch(ctx, s.env.SiteTitle(recordCtx), msgs)
	release()

	err := db.InTx(recordCtx, s.env.DB, func(tx *sql.Tx) error {
		for i, q := range batch {
			reason, failed := failures[i]
			if err := s.record(recordCtx, tx, q, reason, failed, ctx.Err() != nil); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		s.env.Log.Error("recording email results failed; messages may be sent again", "count", len(batch), "error", err)
	}
}

// record settles one message. Every write is scoped to this worker, so one that
// lost its lease cannot overwrite the new owner's result.
func (s *Service) record(ctx context.Context, tx *sql.Tx, q queued, reason string, failed, stopping bool) error {
	const mine = " WHERE id = ? AND worker_id = ? AND status = 'sending'"
	log := s.env.Log.With("message", q.id, "attempt", q.attempts)
	var res sql.Result
	var err error
	switch {
	case !failed:
		res, err = tx.ExecContext(ctx, `UPDATE email_queue
			SET status = 'sent', sent_at = ?, last_error = NULL, lease_expires_at = NULL`+mine,
			db.Now(), q.id, s.workerID)
	case stopping:
		// Cut short by our own shutdown, so it does not count as an attempt.
		res, err = tx.ExecContext(ctx, `UPDATE email_queue
			SET status = 'queued', attempts = attempts - 1, worker_id = NULL, lease_expires_at = NULL`+mine,
			q.id, s.workerID)
	case q.attempts >= int64(s.env.Cfg.EmailMaxAttempts):
		log.Error("giving up on queued email", "error", reason)
		res, err = tx.ExecContext(ctx, `UPDATE email_queue
			SET status = 'failed', last_error = ?, lease_expires_at = NULL`+mine,
			reason, q.id, s.workerID)
	default:
		delay := s.retryDelay(q.attempts)
		log.Warn("queued email failed, will retry", "delay", delay, "error", reason)
		res, err = tx.ExecContext(ctx, `UPDATE email_queue
			SET status = 'queued', scheduled_for = ?, last_error = ?, worker_id = NULL, lease_expires_at = NULL`+mine,
			db.Stamp(time.Now().Add(delay)), reason, q.id, s.workerID)
	}
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 1 {
		return err
	}
	log.Warn("email lease was lost before its result was recorded", "sent", !failed)
	return nil
}

// retryDelay doubles with each attempt, so a mail server that is briefly down
// does not burn every attempt within a minute. The doubling is capped to keep a
// large EMAIL_MAX_ATTEMPTS from overflowing.
func (s *Service) retryDelay(attempts int64) time.Duration {
	doublings := min(max(attempts-1, 0), 10)
	return time.Duration(s.env.Cfg.EmailRetryMinutes) * time.Minute << doublings
}

// keepLease renews this worker's leases until the returned function is called.
// A slow mail server can take longer over a batch than one lease lasts. Errors
// are retried at the next tick, never fatal: the send continues regardless, and
// letting its lease lapse would have another worker send the same messages.
func (s *Service) keepLease(ctx context.Context) (release func()) {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() {
		tick := time.NewTicker(s.env.Cfg.EmailLease / 3)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			_, err := s.env.DB.ExecContext(ctx,
				"UPDATE email_queue SET lease_expires_at = ? WHERE worker_id = ? AND status = 'sending'",
				s.leaseDeadline(), s.workerID)
			if err != nil && ctx.Err() == nil {
				s.env.Log.Warn("renewing email leases failed, will retry", "error", err)
			}
		}
	})
	return func() {
		cancel()
		wg.Wait()
	}
}
