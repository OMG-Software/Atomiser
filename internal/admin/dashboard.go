package admin

import (
	"database/sql"
	"net/http"

	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/web"
)

type dashboardStats struct {
	Users, Videos, ActiveInvites, Processing, Failed, QueuedJobs int
	StorageBytes                                                 int64
	EmailSubscribers, EmailPending, EmailSent, EmailFailed       int
}

type userStorage struct {
	ID     int64
	Name   string
	Videos int
	Bytes  int64
}

type recentUser struct {
	ID                int64
	Name, Email, Role string
	CreatedAt         db.Time
}

type failedJob struct {
	UUID, Title, LastError string
	Attempts               int
	FinishedAt             db.Time
}

type failedEmail struct {
	To, Subject, LastError string
	Attempts               int
	CreatedAt              db.Time
}

func (s *Service) dashboard(w http.ResponseWriter, r *http.Request, _ *web.User) error {
	ctx, conn := r.Context(), s.env.DB

	// expires_at is compared with a bound value in the format we store. SQLite's
	// datetime('now') has a space where ours has a "T", so invites that expired
	// earlier today would count as active.
	//
	// raw_path is cleared when an original is purged but raw_size_bytes is kept,
	// so only originals still on disk count towards storage.
	var st dashboardStats
	err := conn.QueryRowContext(ctx, `
		SELECT
			(SELECT COUNT(*) FROM users),
			(SELECT COUNT(*) FROM videos),
			(SELECT COUNT(*) FROM invites WHERE used_count < max_uses AND expires_at > ? AND revoked_at IS NULL),
			(SELECT COUNT(*) FROM videos WHERE status IN ('uploading', 'processing')),
			(SELECT COUNT(*) FROM videos WHERE status = 'failed'),
			(SELECT COUNT(*) FROM transcode_jobs WHERE status IN ('queued', 'running')),
			(SELECT COALESCE(SUM(size_bytes), 0) FROM video_renditions)
				+ (SELECT COALESCE(SUM(raw_size_bytes), 0) FROM videos WHERE raw_path IS NOT NULL),
			(SELECT COUNT(*) FROM users WHERE notify_new_videos = 1),
			(SELECT COUNT(*) FROM email_queue WHERE status IN ('queued', 'sending')),
			(SELECT COUNT(*) FROM email_queue WHERE status = 'sent'),
			(SELECT COUNT(*) FROM email_queue WHERE status = 'failed')`, db.Now()).
		Scan(&st.Users, &st.Videos, &st.ActiveInvites, &st.Processing, &st.Failed, &st.QueuedJobs,
			&st.StorageBytes, &st.EmailSubscribers, &st.EmailPending, &st.EmailSent, &st.EmailFailed)
	if err != nil {
		return err
	}

	storage, err := collect(ctx, conn, func(rows *sql.Rows, u *userStorage) error {
		return rows.Scan(&u.ID, &u.Name, &u.Videos, &u.Bytes)
	}, `
		SELECT u.id, COALESCE(NULLIF(u.display_name, ''), u.email),
		       (SELECT COUNT(*) FROM videos v WHERE v.owner_id = u.id),
		       (SELECT COALESCE(SUM(v.raw_size_bytes), 0) FROM videos v
		         WHERE v.owner_id = u.id AND v.raw_path IS NOT NULL)
		       + (SELECT COALESCE(SUM(r.size_bytes), 0) FROM video_renditions r
		            JOIN videos v ON r.video_id = v.id WHERE v.owner_id = u.id) AS total_bytes
		FROM users u ORDER BY total_bytes DESC, u.id LIMIT 10`)
	if err != nil {
		return err
	}

	recent, err := collect(ctx, conn, func(rows *sql.Rows, u *recentUser) error {
		return rows.Scan(&u.ID, &u.Name, &u.Email, &u.Role, &u.CreatedAt)
	}, `
		SELECT id, COALESCE(NULLIF(display_name, ''), email), email, role, created_at
		FROM users ORDER BY id DESC LIMIT 5`)
	if err != nil {
		return err
	}

	jobs, err := collect(ctx, conn, func(rows *sql.Rows, j *failedJob) error {
		return rows.Scan(&j.UUID, &j.Title, &j.Attempts, &j.LastError, &j.FinishedAt)
	}, `
		SELECT v.uuid, v.title, j.attempts, COALESCE(j.last_error, ''), j.finished_at
		FROM transcode_jobs j JOIN videos v ON j.video_id = v.id
		WHERE j.status = 'failed' ORDER BY j.id DESC LIMIT 10`)
	if err != nil {
		return err
	}

	emails, err := collect(ctx, conn, func(rows *sql.Rows, m *failedEmail) error {
		return rows.Scan(&m.To, &m.Subject, &m.Attempts, &m.LastError, &m.CreatedAt)
	}, `
		SELECT to_address, subject, attempts, COALESCE(last_error, ''), created_at
		FROM email_queue WHERE status = 'failed' ORDER BY id DESC LIMIT 10`)
	if err != nil {
		return err
	}

	return s.env.Render(w, r, http.StatusOK, "admin/dashboard.html", web.Data{
		"Stats":         st,
		"StorageByUser": storage,
		"RecentUsers":   recent,
		"FailedJobs":    jobs,
		"FailedEmails":  emails,
		"MailEnabled":   s.mailer.Enabled(),
		"NotifyOn":      s.env.Cfg.NotifyNewVideos,
		// Every emailed link is built from SITE_URL, so without it mail that
		// carries one is refused however well SMTP works.
		"SiteURLMissing": s.mailer.Enabled() && !s.mailer.LinksAvailable(),
	})
}
