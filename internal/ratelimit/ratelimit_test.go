package ratelimit_test

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OMG-Software/Atomiser/internal/config"
	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/ratelimit"
)

func setup(t *testing.T) (*ratelimit.Limiter, *sql.DB, *config.Config) {
	t.Helper()
	conn, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := db.Migrate(t.Context(), conn); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{RateLimitEnabled: true, RateLimitWindow: 15 * time.Minute,
		LoginMaxFailuresPerEmail: 3, LoginMaxFailuresPerIP: 5, LockoutMinutes: 15}
	_, err = conn.Exec("INSERT INTO users (email, password_hash, role) VALUES ('real@example.com', 'x', 'member')")
	if err != nil {
		t.Fatal(err)
	}
	return ratelimit.New(cfg, conn, slog.New(slog.NewTextHandler(io.Discard, nil))), conn, cfg
}

func begin(t *testing.T, l *ratelimit.Limiter, scope, email, ip string) (ratelimit.Attempt, int) {
	t.Helper()
	a, wait, err := l.Begin(t.Context(), scope, email, ip)
	if err != nil {
		t.Fatal(err)
	}
	return a, wait
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func locked(t *testing.T, conn *sql.DB) bool {
	t.Helper()
	var until db.Time
	check(t, conn.QueryRow("SELECT locked_until FROM users WHERE email = 'real@example.com'").Scan(&until))
	return until.Valid()
}

// age moves every attempt into the past.
func age(t *testing.T, conn *sql.DB, by time.Duration) {
	t.Helper()
	_, err := conn.Exec("UPDATE login_attempts SET created_at = ?", db.Stamp(time.Now().Add(-by)))
	check(t, err)
}

func TestKnownAndUnknownAddressesAreThrottledAlike(t *testing.T) {
	l, conn, _ := setup(t)
	for _, email := range []string{" Real@Example.COM ", " Ghost@Example.COM "} {
		for i := range 3 {
			if _, wait := begin(t, l, ratelimit.Login, email, ""); wait != 0 {
				t.Fatalf("%q attempt %d: wait %d", email, i, wait)
			}
			check(t, l.ApplyLockout(t.Context(), email))
		}
	}
	if !locked(t, conn) {
		t.Error("the real account was not marked locked")
	}
	// A lock blocks every scope, and the message carries the wait, so all of it
	// has to match for an address that has no users row to be locked.
	for _, scope := range []string{ratelimit.Login, ratelimit.Forgot, ratelimit.Passkey} {
		_, known := begin(t, l, scope, "real@example.com", "")
		_, unknown := begin(t, l, scope, "ghost@example.com", "")
		if known != 15 || unknown != 15 {
			t.Errorf("%s: waits %d and %d, want 15", scope, known, unknown)
		}
	}
}

func TestBlockExpires(t *testing.T) {
	l, conn, _ := setup(t)
	for range 3 {
		begin(t, l, ratelimit.Login, "ghost@example.com", "")
	}
	age(t, conn, 14*time.Minute)
	if _, wait := begin(t, l, ratelimit.Login, "ghost@example.com", ""); wait != 1 {
		t.Errorf("wait = %d, want 1", wait)
	}
	age(t, conn, 16*time.Minute)
	if _, wait := begin(t, l, ratelimit.Login, "ghost@example.com", ""); wait != 0 {
		t.Errorf("wait = %d after the block ended", wait)
	}
}

func TestLockOutlastsTheWindow(t *testing.T) {
	l, conn, cfg := setup(t)
	cfg.LockoutMinutes = 60
	for range 3 {
		begin(t, l, ratelimit.Login, "ghost@example.com", "")
	}
	age(t, conn, 20*time.Minute)
	check(t, l.Prune(t.Context()))
	if _, wait := begin(t, l, ratelimit.Login, "ghost@example.com", ""); wait != 40 {
		t.Errorf("wait = %d, want 40", wait)
	}
}

func TestIPLimitCoversManyAddresses(t *testing.T) {
	l, _, _ := setup(t)
	for i := range 5 {
		begin(t, l, ratelimit.Login, strings.Repeat("x", i+1)+"@example.com", "203.0.113.1")
	}
	if _, wait := begin(t, l, ratelimit.Login, "new@example.com", "203.0.113.1"); wait == 0 {
		t.Error("spraying from one address was not throttled")
	}
	if _, wait := begin(t, l, ratelimit.Login, "new@example.com", "203.0.113.2"); wait != 0 {
		t.Error("another address was throttled")
	}
	if _, wait := begin(t, l, ratelimit.Register, "", "203.0.113.1"); wait != 0 {
		t.Error("another scope was throttled")
	}
}

func TestParallelAttemptsCannotOutrunTheLimit(t *testing.T) {
	l, _, _ := setup(t)
	var mu sync.Mutex
	var wg sync.WaitGroup
	allowed := 0
	for range 20 {
		wg.Go(func() {
			_, wait, err := l.Begin(context.Background(), ratelimit.Login, "real@example.com", "")
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Error(err)
			} else if wait == 0 {
				allowed++
			}
		})
	}
	wg.Wait()
	if allowed != 3 {
		t.Errorf("%d attempts allowed, want 3", allowed)
	}
}

func TestReleaseAndUnlock(t *testing.T) {
	l, conn, _ := setup(t)
	for range 10 {
		a, wait := begin(t, l, ratelimit.Login, "real@example.com", "203.0.113.1")
		if wait != 0 {
			t.Fatal("released attempts still count")
		}
		check(t, l.Release(t.Context(), a))
	}
	for range 3 {
		begin(t, l, ratelimit.Login, "real@example.com", "")
	}
	check(t, l.ApplyLockout(t.Context(), "real@example.com"))
	check(t, l.Unlock(t.Context(), " REAL@example.com"))
	if _, wait := begin(t, l, ratelimit.Login, "real@example.com", ""); wait != 0 || locked(t, conn) {
		t.Errorf("still blocked after Unlock (wait %d)", wait)
	}
}

// A lock set by the Python version is honoured even with no attempts recorded.
func TestExistingLockIsHonoured(t *testing.T) {
	l, conn, _ := setup(t)
	_, err := conn.Exec("UPDATE users SET locked_until = ?", db.Stamp(time.Now().Add(5*time.Minute)))
	check(t, err)
	if _, wait := begin(t, l, ratelimit.Login, "real@example.com", ""); wait != 5 {
		t.Errorf("wait = %d, want 5", wait)
	}
}

func TestDisabled(t *testing.T) {
	l, conn, cfg := setup(t)
	cfg.RateLimitEnabled = false
	for range 10 {
		if _, wait := begin(t, l, ratelimit.Login, "real@example.com", "203.0.113.1"); wait != 0 {
			t.Fatal("throttled while disabled")
		}
		check(t, l.ApplyLockout(t.Context(), "real@example.com"))
	}
	if locked(t, conn) {
		t.Error("locked while disabled")
	}
}

func TestMessage(t *testing.T) {
	if m := ratelimit.Message(1); !strings.Contains(m, "1 minute ") {
		t.Error(m)
	}
	if m := ratelimit.Message(2); !strings.Contains(m, "2 minutes ") {
		t.Error(m)
	}
}
