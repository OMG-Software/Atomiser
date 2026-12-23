// Package invites serves invite management.
package invites

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/mail"
	"github.com/OMG-Software/Atomiser/internal/roles"
	"github.com/OMG-Software/Atomiser/internal/security"
	"github.com/OMG-Software/Atomiser/internal/web"
)

const (
	defaultHours = 48
	maxHours     = 168
	maxUses      = 25
	maxNote      = 200
)

// Service serves the invite routes.
type Service struct {
	env    *web.Env
	mailer *mail.Mailer
}

// New returns a Service.
func New(env *web.Env, m *mail.Mailer) *Service { return &Service{env, m} }

// Register adds the routes.
func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /invites", func(w http.ResponseWriter, _ *http.Request) { web.Redirect(w, "/invites/") })
	mux.Handle("GET /invites/{$}", s.env.Role(roles.Admin, func(w http.ResponseWriter, r *http.Request, _ *web.User) error {
		return s.render(w, r, defaultHours, "", nil)
	}))
	mux.Handle("POST /invites/create", s.env.Role(roles.Admin, s.create))
	mux.Handle("POST /invites/{id}/revoke", s.env.Role(roles.Admin, s.revoke))
}

type invite struct {
	ID                            int64
	Creator, UsedBy, Note, Status string
	Uses, MaxUses                 int
	CreatedAt, ExpiresAt          db.Time
}

// Active reports whether the link can still be used to register.
func (i invite) Active() bool { return i.Status == "Active" }

// emailResult says what became of a request to email the link. Class is an
// alert style.
type emailResult struct{ Class, Text string }

// render shows the invites page. newURL is the link just created, if any.
func (s *Service) render(w http.ResponseWriter, r *http.Request, hours int, newURL string, emailed *emailResult) error {
	invites, err := s.list(r.Context())
	if err != nil {
		return err
	}
	active := 0
	for _, i := range invites {
		if i.Active() {
			active++
		}
	}
	return s.env.Render(w, r, http.StatusOK, "admin/invites.html", web.Data{
		"Invites":      invites,
		"Active":       active,
		"MailEnabled":  s.mailer.Enabled(),
		"MaxUses":      maxUses,
		"ExpiresHours": hours,
		"NewURL":       newURL,
		"Emailed":      emailed,
	})
}

func (s *Service) list(ctx context.Context) ([]invite, error) {
	rows, err := s.env.DB.QueryContext(ctx, `
		SELECT i.id, COALESCE(c.email, ''), COALESCE(u.email, ''), COALESCE(i.note, ''),
		       i.used_count, i.max_uses, i.created_at, i.expires_at,
		       CASE WHEN i.revoked_at IS NOT NULL THEN 'Revoked'
		            WHEN i.used_count >= i.max_uses THEN 'Fully used'
		            WHEN i.expires_at <= ? THEN 'Expired'
		            ELSE 'Active' END
		FROM invites i
		LEFT JOIN users c ON i.created_by = c.id
		LEFT JOIN users u ON i.used_by = u.id
		ORDER BY i.created_at DESC, i.id DESC`, db.Now())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []invite
	for rows.Next() {
		var i invite
		if err := rows.Scan(&i.ID, &i.Creator, &i.UsedBy, &i.Note, &i.Uses, &i.MaxUses, &i.CreatedAt, &i.ExpiresAt, &i.Status); err != nil {
			return nil, err
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

func (s *Service) create(w http.ResponseWriter, r *http.Request, user *web.User) error {
	if err := s.env.ParseForm(w, r); err != nil {
		return err
	}
	hours, err := clampedInt(r, "expires_hours", defaultHours, maxHours)
	if err != nil {
		return err
	}
	uses, err := clampedInt(r, "max_uses", 1, maxUses)
	if err != nil {
		return err
	}
	note := []rune(strings.TrimSpace(r.PostFormValue("note")))
	note = note[:min(len(note), maxNote)]
	sendTo := strings.ToLower(strings.TrimSpace(r.PostFormValue("send_to")))

	token := security.NewToken()
	res, err := s.env.DB.ExecContext(r.Context(), `
		INSERT INTO invites (token_hash, created_by, max_uses, expires_at, note) VALUES (?, ?, ?, ?, NULLIF(?, ''))`,
		security.HashToken(token), user.ID, uses, db.Stamp(time.Now().Add(time.Duration(hours)*time.Hour)), string(note))
	if err != nil {
		return err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	inviteID := strconv.FormatInt(id, 10)
	s.env.Audit(r, user.ID, "invite_created", "invite", inviteID)

	path := "/auth/register?token=" + token
	var emailed *emailResult
	if sendTo != "" {
		emailed = s.email(r, user, sendTo, path, hours)
		if emailed.Class == "success" {
			s.env.Audit(r, user.ID, "invite_emailed", "invite", inviteID)
		}
	}
	// Only the hash is stored, so this is the one time the link can be shown.
	// DisplayURL may use the request's Host header, which is safe solely because
	// the page goes back to whoever sent that header.
	w.Header().Set("Cache-Control", "no-store")
	return s.render(w, r, hours, s.mailer.DisplayURL(r, path), emailed)
}

// email sends an invite link while the admin waits. Other mail is queued so that
// response times reveal nothing; here the sender already knows the address and
// wants to hear whether it worked.
func (s *Service) email(r *http.Request, user *web.User, to, path string, hours int) *emailResult {
	if !s.mailer.Enabled() {
		return &emailResult{"error", "Email is not configured on this server, so the link was not sent."}
	}
	link, err := s.mailer.Link(path)
	if err != nil { // never fall back to a URL built from the Host header
		return &emailResult{"error", "SITE_URL is not set on this server, so an invite link cannot be emailed safely. " +
			"Copy the link below instead."}
	}
	if !s.mailer.SendInvite(r.Context(), to, link, s.env.SiteTitle(r.Context()), user.Name(), hours) {
		return &emailResult{"error", "The invite was created, but the email could not be sent. Copy the link below instead."}
	}
	return &emailResult{"success", "Invite emailed to " + to + "."}
}

func (s *Service) revoke(w http.ResponseWriter, r *http.Request, user *web.User) error {
	if err := s.env.ParseForm(w, r); err != nil {
		return err
	}
	notFound := web.NotFound("Invite not found")
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return notFound
	}
	// COALESCE keeps the original time if it was already revoked.
	res, err := s.env.DB.ExecContext(r.Context(),
		"UPDATE invites SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ?", db.Now(), id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return notFound
	}
	s.env.Audit(r, user.ID, "invite_revoked", "invite", strconv.FormatInt(id, 10))
	web.Redirect(w, "/invites/?revoked=1")
	return nil
}

// clampedInt reads a number between 1 and limit, or fallback if left blank.
func clampedInt(r *http.Request, field string, fallback, limit int) (int, error) {
	v := strings.TrimSpace(r.PostFormValue(field))
	if v == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, web.BadRequest("Invalid number for " + field)
	}
	return max(1, min(n, limit)), nil
}
