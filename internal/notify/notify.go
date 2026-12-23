// Package notify owns the outbound email queue, its worker, new-video
// notifications and the unsubscribe pages.
//
// Mail is queued rather than sent where it is needed. A new video fans out to
// every member, and a request that waited on an SMTP round trip would reveal by
// its timing whether an account exists.
package notify

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/mail"
	"github.com/OMG-Software/Atomiser/internal/security"
	"github.com/OMG-Software/Atomiser/internal/web"
)

// kindNewVideo marks bulk mail: it is sent after everything else, and it alone
// carries unsubscribe headers.
const kindNewVideo = "new_video"

// Service queues and delivers email.
type Service struct {
	env      *web.Env
	mailer   *mail.Mailer
	workerID string // identifies this process in email_queue.worker_id
}

// New returns a Service.
func New(env *web.Env, mailer *mail.Mailer) *Service {
	host, err := os.Hostname()
	if err != nil {
		host = "unknown"
	}
	return &Service{
		env: env, mailer: mailer,
		workerID: fmt.Sprintf("%s:%d:%s", host, os.Getpid(), security.Token(6)),
	}
}

// Register adds the unsubscribe routes.
func (s *Service) Register(mux *http.ServeMux) {
	mux.Handle("GET /notifications/unsubscribe", s.env.Handle(s.unsubscribePage))
	mux.Handle("POST /notifications/unsubscribe", s.env.Handle(s.unsubscribe))
}

// Enqueue puts a message on the outbound queue using q, which may be a
// transaction. It reports false when mail is not configured. userID 0 means the
// recipient has no account.
func (s *Service) Enqueue(ctx context.Context, q db.Querier, kind string, userID int64, msg mail.Message) (bool, error) {
	if !s.mailer.Enabled() {
		return false, nil
	}
	now := db.Now()
	_, err := q.ExecContext(ctx, `
		INSERT INTO email_queue (user_id, to_address, subject, body, kind, status, scheduled_for, created_at)
		VALUES (?, ?, ?, ?, ?, 'queued', ?, ?)`,
		sql.NullInt64{Int64: userID, Valid: userID != 0}, msg.To, msg.Subject, msg.Body, kind, now, now)
	return err == nil, err
}

// Preference reports whether a user receives new-video mail.
func (s *Service) Preference(ctx context.Context, userID int64) (bool, error) {
	var enabled bool
	err := s.env.DB.QueryRowContext(ctx, "SELECT notify_new_videos FROM users WHERE id = ?", userID).Scan(&enabled)
	return enabled, err
}

// SetPreference turns new-video mail on or off for a user.
func (s *Service) SetPreference(ctx context.Context, userID int64, enabled bool) error {
	_, err := s.env.DB.ExecContext(ctx, "UPDATE users SET notify_new_videos = ? WHERE id = ?", enabled, userID)
	return err
}

type recipient struct {
	id           int64
	email, token string
}

// QueueNewVideo queues one notification per subscriber for a video that has
// become visible, at most once per video. It returns the number queued.
//
// The conditional UPDATE of notified_at is what makes it safe to call again
// after a retried transcode or a second visibility change. The claim, the
// unsubscribe tokens and every queue row commit together: if the claim could
// outlive a failed fan-out, each retry would return early and those
// notifications would be lost for good.
func (s *Service) QueueNewVideo(ctx context.Context, videoID int64) (int, error) {
	if !s.env.Cfg.NotifyNewVideos || !s.mailer.Enabled() {
		return 0, nil
	}
	queued := 0
	var uuid string
	err := db.InTx(ctx, s.env.DB, func(tx *sql.Tx) error {
		var ownerID int64
		var title, uploader string
		var description sql.NullString
		// An owner without a display name must not have their address sent to
		// every subscriber instead.
		err := tx.QueryRowContext(ctx, `
			SELECT v.uuid, v.title, v.description, v.owner_id, COALESCE(NULLIF(u.display_name, ''), 'Member')
			FROM videos v JOIN users u ON v.owner_id = u.id
			WHERE v.id = ? AND v.status = 'ready' AND v.visibility = 'site' AND v.notified_at IS NULL`, videoID).
			Scan(&uuid, &title, &description, &ownerID, &uploader)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// Checked before claiming, so the notification can still go out once
		// SITE_URL has been set.
		if !s.mailer.LinksAvailable() {
			s.env.Log.Error("SITE_URL is not set, so notification links cannot be built; skipping notifications", "video", uuid)
			return nil
		}
		res, err := tx.ExecContext(ctx,
			"UPDATE videos SET notified_at = ? WHERE id = ? AND notified_at IS NULL", db.Now(), videoID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return err
		}

		recipients, err := subscribers(ctx, tx, ownerID)
		if err != nil {
			return err
		}
		siteTitle := db.SiteTitle(ctx, tx)
		videoURL, err := s.mailer.Link("/videos/" + uuid)
		if err != nil {
			return err
		}
		for _, to := range recipients {
			if to.token == "" {
				to.token = security.NewToken()
				if _, err := tx.ExecContext(ctx,
					"UPDATE users SET notify_token = ? WHERE id = ?", to.token, to.id); err != nil {
					return err
				}
			}
			unsubscribeURL, err := s.unsubscribeURL(to.token)
			if err != nil {
				return err
			}
			_, err = s.Enqueue(ctx, tx, kindNewVideo, to.id, mail.Message{
				To:      to.email,
				Subject: fmt.Sprintf("New video on %s: %s", siteTitle, title),
				Body:    newVideoBody(siteTitle, uploader, title, description.String, videoURL, unsubscribeURL),
			})
			if err != nil {
				return err
			}
		}
		queued = len(recipients)
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("queueing notifications for video %d: %w", videoID, err)
	}
	if queued > 0 {
		s.env.Log.Info("queued new-video notifications", "video", uuid, "count", queued)
	}
	return queued, nil
}

func subscribers(ctx context.Context, q db.Querier, exceptUser int64) ([]recipient, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, email, COALESCE(notify_token, '') FROM users
		WHERE notify_new_videos = 1 AND id != ? AND email != ''
		ORDER BY id`, exceptUser)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []recipient
	for rows.Next() {
		var r recipient
		if err := rows.Scan(&r.id, &r.email, &r.token); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// unsubscribeURL builds the link carrying a user's notify_token. Unlike session
// and invite tokens it is stored in the clear, because every message repeats it.
// It grants nothing beyond changing that user's notification preference.
func (s *Service) unsubscribeURL(token string) (string, error) {
	return s.mailer.Link("/notifications/unsubscribe?token=" + token)
}

const maxDescription = 400

func newVideoBody(siteTitle, uploader, title, description, videoURL, unsubscribeURL string) string {
	description = strings.TrimSpace(description)
	if r := []rune(description); len(r) > maxDescription {
		description = strings.TrimSpace(string(r[:maxDescription])) + "..."
	}
	if description != "" {
		description = "\n" + description + "\n"
	}
	return fmt.Sprintf(`%s posted a new video on %s.

%s
%s
Watch it here:
%s

---
You are receiving this because you are a member of %s with new-video notifications turned on.
Turn them off:
%s
`, uploader, siteTitle, title, description, videoURL, siteTitle, unsubscribeURL)
}
