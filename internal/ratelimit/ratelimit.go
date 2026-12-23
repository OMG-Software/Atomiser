// Package ratelimit throttles the authentication endpoints with a sliding
// window of attempts kept in SQLite, so the protection travels with the
// application rather than depending on a particular reverse proxy.
//
// Two keys are tracked per scope: the email address the client submitted, and
// the source address with a much higher threshold, to catch one host spraying
// many accounts. Counting the submitted address rather than a resolved user
// means an unknown address is throttled exactly like a real one; any difference
// between the two would reveal which accounts exist.
package ratelimit

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/OMG-Software/Atomiser/internal/config"
	"github.com/OMG-Software/Atomiser/internal/db"
)

// Scopes counted separately.
const (
	Login    = "login"
	Register = "register"
	Passkey  = "passkey"
	Forgot   = "forgot"
)

// Limiter counts failures.
type Limiter struct {
	cfg *config.Config
	db  *sql.DB
	log *slog.Logger
}

// New returns a Limiter.
func New(cfg *config.Config, conn *sql.DB, log *slog.Logger) *Limiter {
	return &Limiter{cfg, conn, log}
}

// NormalizeEmail is the one canonical form of a submitted address. Every lookup,
// count and record of an address must use it: recording one form and counting
// another silently disables the limiter for unknown addresses only.
func NormalizeEmail(email string) string { return strings.TrimSpace(strings.ToLower(email)) }

// Attempt identifies the rows of an attempt that has been counted as a failure.
type Attempt []int64

// Begin counts an attempt and reports how many minutes the caller must wait, or
// 0 if it may proceed. A refused attempt is not counted. email and ip may be
// empty.
//
// The attempt is counted before its outcome is known, in the same transaction as
// the check: checking first and counting afterwards would let a burst of parallel
// requests all pass the check. Call Release or Unlock once it proves legitimate.
func (l *Limiter) Begin(ctx context.Context, scope, email, ip string) (Attempt, int, error) {
	if !l.cfg.RateLimitEnabled {
		return nil, 0, nil
	}
	return l.BeginWith(ctx, scope, email, ip, func(*sql.Tx, Attempt) error { return nil })
}

// BeginWith is Begin for a request that must not reveal whether an account
// exists. If the attempt may proceed, fn does the request's writes in the same
// transaction. There is then exactly one commit whatever fn finds; a commit waits
// for the disk, so an extra one for real accounts would show in the response time.
func (l *Limiter) BeginWith(ctx context.Context, scope, email, ip string, fn func(*sql.Tx, Attempt) error) (Attempt, int, error) {
	var attempt Attempt
	email = NormalizeEmail(email)
	now := time.Now()
	wait := 0
	err := db.InTx(ctx, l.db, func(tx *sql.Tx) error {
		if !l.cfg.RateLimitEnabled {
			return fn(tx, nil)
		}
		until, err := l.blockedUntil(ctx, tx, scope, email, ip)
		if err != nil {
			return err
		}
		if until.After(now) {
			wait = int(math.Ceil(until.Sub(now).Minutes()))
			return nil
		}
		for _, key := range [][2]string{{"email", email}, {"ip", ip}} {
			if key[1] == "" {
				continue
			}
			res, err := tx.ExecContext(ctx, `
				INSERT INTO login_attempts (scope, key_kind, key_value, successful, created_at)
				VALUES (?, ?, ?, 0, ?)`, scope, key[0], key[1], db.Stamp(now))
			if err != nil {
				return err
			}
			id, err := res.LastInsertId()
			if err != nil {
				return err
			}
			attempt = append(attempt, id)
		}
		return fn(tx, attempt)
	})
	return attempt, wait, err
}

// Release forgets an attempt that turned out not to be a failure.
func (l *Limiter) Release(ctx context.Context, a Attempt) error {
	for _, id := range a {
		if _, err := l.db.ExecContext(ctx, "DELETE FROM login_attempts WHERE id = ?", id); err != nil {
			return err
		}
	}
	return nil
}

// ApplyLockout stamps the account as locked if its failed logins have reached the
// threshold. The stamp shows administrators what is going on; the throttle itself
// is derived from the attempts, which exist for unknown addresses too.
func (l *Limiter) ApplyLockout(ctx context.Context, email string) error {
	if !l.cfg.RateLimitEnabled {
		return nil
	}
	email = NormalizeEmail(email)
	until, err := l.keyBlockedUntil(ctx, l.db, Login, "email", email, l.cfg.LoginMaxFailuresPerEmail)
	if err != nil || !until.After(time.Now()) {
		return err
	}
	res, err := l.db.ExecContext(ctx, "UPDATE users SET locked_until = ? WHERE email = ?", db.Stamp(until), email)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	l.log.Warn("account locked after repeated failed logins", "email", email, "until", until)
	return nil
}

// Unlock clears an account lock, together with the failed attempts behind it:
// leaving those would keep the address throttled.
func (l *Limiter) Unlock(ctx context.Context, email string) error {
	email = NormalizeEmail(email)
	return db.InTx(ctx, l.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE users SET locked_until = NULL WHERE email = ?", email); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			DELETE FROM login_attempts
			WHERE scope IN (?, ?) AND key_kind = 'email' AND key_value = ?`, Login, Passkey, email)
		return err
	})
}

// Prune drops attempts too old to matter, so the table stays small.
func (l *Limiter) Prune(ctx context.Context) error {
	_, err := l.db.ExecContext(ctx, "DELETE FROM login_attempts WHERE created_at < ?",
		db.Stamp(time.Now().Add(-l.cfg.RateLimitWindow-l.lockout())))
	return err
}

// Message is the text shown to a throttled client.
func Message(minutes int) string {
	unit := "minutes"
	if minutes == 1 {
		unit = "minute"
	}
	return fmt.Sprintf("Too many attempts. For security, please wait about %d %s before trying again.", minutes, unit)
}

func (l *Limiter) lockout() time.Duration { return time.Duration(l.cfg.LockoutMinutes) * time.Minute }

// blockedUntil is the latest time any of the caller's keys is blocked until.
func (l *Limiter) blockedUntil(ctx context.Context, q db.Querier, scope, email, ip string) (time.Time, error) {
	var until time.Time
	later := func(t time.Time) {
		if t.After(until) {
			until = t
		}
	}
	if email != "" {
		// Locks stamped by an earlier version may have no attempts left behind them.
		var locked db.Time
		err := q.QueryRowContext(ctx, "SELECT locked_until FROM users WHERE email = ?", email).Scan(&locked)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return until, err
		}
		later(locked.Time)
		// A locked account is refused in every scope, so an unknown address with
		// too many failed logins has to be as well.
		for _, s := range []string{scope, Login} {
			t, err := l.keyBlockedUntil(ctx, q, s, "email", email, l.cfg.LoginMaxFailuresPerEmail)
			if err != nil {
				return until, err
			}
			later(t)
		}
	}
	if ip != "" {
		t, err := l.keyBlockedUntil(ctx, q, scope, "ip", ip, l.cfg.LoginMaxFailuresPerIP)
		if err != nil {
			return until, err
		}
		later(t)
	}
	return until, nil
}

// keyBlockedUntil returns when a key's block ends, or the zero time if its latest
// `limit` failures did not all fall within one window.
func (l *Limiter) keyBlockedUntil(ctx context.Context, q db.Querier, scope, kind, value string, limit int) (time.Time, error) {
	var newest, oldest db.Time
	var n int
	err := q.QueryRowContext(ctx, `
		SELECT COUNT(*), MAX(created_at), MIN(created_at) FROM (
			SELECT created_at FROM login_attempts
			WHERE scope = ? AND key_kind = ? AND key_value = ? AND successful = 0
			ORDER BY created_at DESC LIMIT ?)`, scope, kind, value, limit).Scan(&n, &newest, &oldest)
	if err != nil || n < limit || newest.Sub(oldest.Time) >= l.cfg.RateLimitWindow {
		return time.Time{}, err
	}
	locked, window := newest.Add(l.lockout()), oldest.Add(l.cfg.RateLimitWindow)
	if window.After(locked) {
		return window, nil
	}
	return locked, nil
}
