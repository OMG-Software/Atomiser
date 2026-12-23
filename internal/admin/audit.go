package admin

import (
	"database/sql"
	"net/http"
	"strconv"
	"strings"

	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/web"
)

const auditPageSize = 50

type auditFilter struct {
	Action, Since, Until string
	UserID               int64 // 0 means any
}

// Active reports whether anything is being filtered out.
func (f auditFilter) Active() bool { return f != auditFilter{} }

func (f auditFilter) where() (string, []any) {
	var terms []string
	var args []any
	add := func(term string, arg any) { terms, args = append(terms, term), append(args, arg) }
	if f.Action != "" {
		add("a.action = ?", f.Action)
	}
	if f.UserID != 0 {
		add("a.user_id = ?", f.UserID)
	}
	// Dates arrive as YYYY-MM-DD from <input type="date"> and created_at is
	// always SQLite's own "YYYY-MM-DD HH:MM:SS", so they compare as strings.
	if f.Since != "" {
		add("a.created_at >= ?", f.Since)
	}
	if f.Until != "" {
		add("a.created_at <= ?", f.Until+" 23:59:59")
	}
	if len(terms) == 0 {
		return "", nil
	}
	return "WHERE " + strings.Join(terms, " AND "), args
}

type auditEntry struct {
	Action, UserEmail, TargetType, TargetID, IP, UserAgent string
	UserID                                                 int64
	CreatedAt                                              db.Time
}

func (s *Service) auditLog(w http.ResponseWriter, r *http.Request, _ *web.User) error {
	ctx, query := r.Context(), r.URL.Query()
	filter := auditFilter{Action: query.Get("action"), Since: query.Get("since"), Until: query.Get("until")}

	// The filter form submits user_id even when it was left blank.
	if v := strings.TrimSpace(query.Get("user_id")); v != "" {
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return web.BadRequest("Invalid user ID")
		}
		filter.UserID = id
	}
	page := 1
	if v := query.Get("page"); v != "" {
		n, err := strconv.ParseInt(v, 10, 32) // 32 bits, so the offset cannot overflow
		if err != nil || n < 1 {
			return web.BadRequest("Invalid page number")
		}
		page = int(n)
	}

	where, args := filter.where()
	var total int
	if err := s.env.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM audit_log a "+where, args...).Scan(&total); err != nil {
		return err
	}

	entries, err := collect(ctx, s.env.DB, func(rows *sql.Rows, e *auditEntry) error {
		return rows.Scan(&e.Action, &e.TargetType, &e.TargetID, &e.IP, &e.UserAgent, &e.CreatedAt, &e.UserEmail, &e.UserID)
	}, `
		SELECT a.action, COALESCE(a.target_type, ''), COALESCE(a.target_id, ''), COALESCE(a.ip, ''),
		       COALESCE(a.user_agent, ''), a.created_at, COALESCE(u.email, ''), COALESCE(u.id, 0)
		FROM audit_log a LEFT JOIN users u ON a.user_id = u.id `+where+`
		ORDER BY a.id DESC LIMIT ? OFFSET ?`,
		append(args, auditPageSize, int64(page-1)*auditPageSize)...)
	if err != nil {
		return err
	}

	actions, err := collect(ctx, s.env.DB, func(rows *sql.Rows, a *string) error { return rows.Scan(a) },
		"SELECT DISTINCT action FROM audit_log ORDER BY action")
	if err != nil {
		return err
	}

	return s.env.Render(w, r, http.StatusOK, "admin/audit.html", web.Data{
		"Entries": entries,
		"Actions": actions,
		"Filter":  filter,
		"Total":   total,
		"Page":    page,
		"Pages":   max(1, (total+auditPageSize-1)/auditPageSize),
	})
}
