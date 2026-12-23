package notify_test

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OMG-Software/Atomiser/internal/config"
	"github.com/OMG-Software/Atomiser/internal/db"
	"github.com/OMG-Software/Atomiser/internal/mail"
	"github.com/OMG-Software/Atomiser/internal/mail/mailtest"
	"github.com/OMG-Software/Atomiser/internal/roles"
	"github.com/OMG-Software/Atomiser/internal/testutil"
)

// newHarness has mail configured. Nothing listens there unless srv is given.
func newHarness(t *testing.T, srv *mailtest.Server, configure ...func(*config.Config)) *testutil.Harness {
	host, port := "127.0.0.1", 1
	if srv != nil {
		host, port = srv.Host, srv.Port
	}
	quick := func(c *config.Config) { c.EmailPoll, c.SMTPTimeout = 10*time.Millisecond, 5*time.Second }
	return testutil.New(t, append([]func(*config.Config){testutil.WithMail(host, port), quick}, configure...)...)
}

// addVideo stores a ready, site-visible video.
func addVideo(h *testutil.Harness, owner testutil.User, title string) int64 {
	return h.Exec(`INSERT INTO videos (uuid, owner_id, title, visibility, status)
		VALUES (lower(hex(randomblob(16))), ?, ?, 'site', 'ready')`, owner.ID, title)
}

func queueVideo(t *testing.T, h *testutil.Harness, id int64) int {
	t.Helper()
	n, err := h.App.Notify.QueueNewVideo(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func enqueue(t *testing.T, h *testutil.Harness, kind, to string) int64 {
	t.Helper()
	ok, err := h.App.Notify.Enqueue(t.Context(), h.DB, kind, 0, mail.Message{To: to, Subject: "s", Body: "b"})
	if err != nil || !ok {
		t.Fatalf("Enqueue = %v, %v", ok, err)
	}
	return int64(h.Int("SELECT MAX(id) FROM email_queue"))
}

// startWorker runs the queue worker; the returned function stops it and waits.
func startWorker(t *testing.T, h *testutil.Harness) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- h.App.Notify.Run(ctx) }()
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(10 * time.Second):
			t.Error("the worker did not stop")
		}
	}
	t.Cleanup(stop)
	return stop
}

func waitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !condition(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func count(h *testutil.Harness, status string) int {
	return h.Int("SELECT COUNT(*) FROM email_queue WHERE status = ?", status)
}

func texts(t *testing.T, h *testutil.Harness, query string) []string {
	t.Helper()
	rows, err := h.DB.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestNewVideoQueuesOneEmailPerSubscriber(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	owner := h.CreateUser("owner@example.com", roles.Member)
	h.CreateUser("a@example.com", roles.Member)
	h.CreateUser("b@example.com", roles.Admin)
	optedOut := h.CreateUser("out@example.com", roles.Member)
	if err := h.App.Notify.SetPreference(t.Context(), optedOut.ID, false); err != nil {
		t.Fatal(err)
	}
	id := addVideo(h, owner, "Bridge timelapse")
	h.Exec("UPDATE videos SET description = ? WHERE id = ?", strings.Repeat("é", 500), id)

	if n := queueVideo(t, h, id); n != 2 {
		t.Fatalf("queued %d", n)
	}
	got := texts(t, h, "SELECT to_address || ' ' || kind || ' ' || status FROM email_queue ORDER BY id")
	if want := []string{"a@example.com new_video queued", "b@example.com new_video queued"}; !slices.Equal(got, want) {
		t.Errorf("queue = %q", got)
	}
	if subject := h.Text("SELECT subject FROM email_queue"); !strings.HasSuffix(subject, ": Bridge timelapse") {
		t.Errorf("subject = %q", subject)
	}
	body := h.Text("SELECT body FROM email_queue WHERE to_address = 'a@example.com'")
	for _, want := range []string{
		"owner posted a new video on ",
		"\n\nBridge timelapse\n\n" + strings.Repeat("é", 400) + "...\n\nWatch it here:\n",
		"https://videos.example.com/videos/" + h.Text("SELECT uuid FROM videos") + "\n",
		"https://videos.example.com/notifications/unsubscribe?token=" +
			h.Text("SELECT notify_token FROM users WHERE email = 'a@example.com'") + "\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
	tokens := texts(t, h, "SELECT DISTINCT notify_token FROM users WHERE notify_token IS NOT NULL ORDER BY id")
	if len(tokens) != 2 {
		t.Errorf("tokens are not distinct per recipient: %q", tokens)
	}

	// Asking again must not email everyone twice.
	if n := queueVideo(t, h, id); n != 0 || h.Int("SELECT COUNT(*) FROM email_queue") != 2 {
		t.Errorf("second call queued %d", n)
	}
	// Tokens already sent out must keep working.
	queueVideo(t, h, addVideo(h, owner, "Another"))
	if again := texts(t, h, "SELECT DISTINCT notify_token FROM users WHERE notify_token IS NOT NULL ORDER BY id"); !slices.Equal(again, tokens) {
		t.Error("unsubscribe tokens changed")
	}
}

func TestNewVideoHidesEmailOfNamelessOwner(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	owner := h.CreateUser("secret@example.com", roles.Member)
	h.CreateUser("a@example.com", roles.Member)
	for _, name := range []any{nil, ""} {
		h.Exec("DELETE FROM email_queue")
		h.Exec("UPDATE users SET display_name = ? WHERE id = ?", name, owner.ID)
		if n := queueVideo(t, h, addVideo(h, owner, "Clip")); n != 1 {
			t.Fatalf("name %v: queued %d", name, n)
		}
		mail := h.Text("SELECT subject || char(10) || body FROM email_queue")
		if strings.Contains(mail, "secret") || !strings.Contains(mail, "Member posted a new video on ") {
			t.Errorf("name %v:\n%s", name, mail)
		}
	}
}

func TestNewVideoNotifiesNobody(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		configure func(*config.Config)
		video     string // SQL assignment applied to the video
	}{
		"private":      {video: "visibility = 'private'"},
		"unready":      {video: "status = 'processing'"},
		"switched off": {configure: func(c *config.Config) { c.NotifyNewVideos = false }},
		"no smtp":      {configure: func(c *config.Config) { c.SMTPHost = "" }},
		"no site url":  {configure: func(c *config.Config) { c.SiteURL = "" }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var configure []func(*config.Config)
			if tc.configure != nil {
				configure = append(configure, tc.configure)
			}
			h := newHarness(t, nil, configure...)
			h.CreateUser("a@example.com", roles.Member)
			id := addVideo(h, h.CreateUser("owner@example.com", roles.Member), "Clip")
			if tc.video != "" {
				h.Exec("UPDATE videos SET " + tc.video)
			}
			if n := queueVideo(t, h, id); n != 0 || h.Int("SELECT COUNT(*) FROM email_queue") != 0 {
				t.Errorf("queued %d", n)
			}
			// Not claimed, so it can still go out once the cause is fixed.
			if h.Int("SELECT COUNT(*) FROM videos WHERE notified_at IS NOT NULL") != 0 {
				t.Error("the video was marked as notified")
			}
		})
	}
	h := newHarness(t, nil)
	if n := queueVideo(t, h, 999); n != 0 {
		t.Errorf("missing video queued %d", n)
	}
}

func TestFailedFanOutRollsBackTheClaim(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	h.CreateUser("a@example.com", roles.Member)
	h.CreateUser("b@example.com", roles.Member)
	id := addVideo(h, h.CreateUser("owner@example.com", roles.Member), "Clip")
	h.Exec(`CREATE TRIGGER fail BEFORE INSERT ON email_queue WHEN NEW.to_address = 'b@example.com'
		BEGIN SELECT RAISE(ABORT, 'disk full'); END`)

	if _, err := h.App.Notify.QueueNewVideo(t.Context(), id); err == nil {
		t.Fatal("no error")
	}
	if h.Int("SELECT COUNT(*) FROM email_queue") != 0 ||
		h.Int("SELECT COUNT(*) FROM videos WHERE notified_at IS NOT NULL") != 0 ||
		h.Int("SELECT COUNT(*) FROM users WHERE notify_token IS NOT NULL") != 0 {
		t.Error("the failed fan-out left something behind")
	}
	h.Exec("DROP TRIGGER fail")
	if n := queueVideo(t, h, id); n != 2 {
		t.Errorf("retry queued %d", n)
	}
}

func TestEnqueue(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil)
	user := h.CreateUser("a@example.com", roles.Member)
	err := db.InTx(t.Context(), h.DB, func(tx *sql.Tx) error {
		if _, err := h.App.Notify.Enqueue(t.Context(), tx, "password_reset", user.ID, mail.Message{To: "a@example.com"}); err != nil {
			return err
		}
		return context.Canceled
	})
	if err == nil || h.Int("SELECT COUNT(*) FROM email_queue") != 0 {
		t.Error("Enqueue ignored the caller's transaction")
	}
	enqueue(t, h, "password_reset", "a@example.com")
	if h.Int("SELECT COUNT(*) FROM email_queue WHERE user_id IS NULL AND kind = 'password_reset'") != 1 {
		t.Error("message without an account was not stored")
	}

	h = newHarness(t, nil, func(c *config.Config) { c.SMTPFrom = "" })
	ok, err := h.App.Notify.Enqueue(t.Context(), h.DB, "x", 0, mail.Message{To: "a@example.com"})
	if ok || err != nil || h.Int("SELECT COUNT(*) FROM email_queue") != 0 {
		t.Errorf("Enqueue without SMTP = %v, %v", ok, err)
	}
}

func TestWorkerDelivers(t *testing.T) {
	t.Parallel()
	srv := mailtest.New(t, mailtest.Options{})
	h := newHarness(t, srv, func(c *config.Config) { c.EmailBatchSize = 2 })
	for _, email := range []string{"a@example.com", "b@example.com", "c@example.com"} {
		h.CreateUser(email, roles.Member)
	}
	queueVideo(t, h, addVideo(h, h.CreateUser("owner@example.com", roles.Member), "Clip"))
	// This user could unsubscribe, but not from a password reset.
	reset := h.CreateUser("reset@example.com", roles.Member)
	h.Exec("UPDATE users SET notify_token = 'token' WHERE id = ?", reset.ID)
	if _, err := h.App.Notify.Enqueue(t.Context(), h.DB, "password_reset", reset.ID,
		mail.Message{To: reset.Email, Subject: "s", Body: "b"}); err != nil {
		t.Fatal(err)
	}
	startWorker(t, h)
	waitFor(t, "delivery", func() bool { return count(h, "sent") == 4 })

	// The reset was queued last but must not wait behind the fan-out.
	want := []string{"reset@example.com", "a@example.com", "b@example.com", "c@example.com"}
	if got := srv.Recipients(); !slices.Equal(got, want) {
		t.Errorf("delivered to %q", got)
	}
	sessions := 0
	for _, cmd := range srv.Commands() {
		if strings.HasPrefix(cmd, "EHLO") {
			sessions++
		}
	}
	if sessions != 2 {
		t.Errorf("%d connections for 4 messages in batches of 2", sessions)
	}
	for _, msg := range srv.Messages() {
		header, _ := msg.Parse(t)
		link := ""
		if msg.To != "reset@example.com" {
			link = "<https://videos.example.com/notifications/unsubscribe?token=" +
				h.Text("SELECT notify_token FROM users WHERE email = ?", msg.To) + ">"
		}
		if got := header.Get("List-Unsubscribe"); got != link {
			t.Errorf("%s: List-Unsubscribe = %q, want %q", msg.To, got, link)
		}
	}
	if h.Int("SELECT COUNT(*) FROM email_queue WHERE sent_at IS NULL OR attempts != 1 OR lease_expires_at IS NOT NULL") != 0 {
		t.Error("sent rows are not settled")
	}
}

func TestFailureIsRetriedWithBackoffThenAbandoned(t *testing.T) {
	t.Parallel()
	srv := mailtest.New(t, mailtest.Options{Reply: func(cmd string) string {
		if cmd == "RCPT TO:<bad@example.com>" {
			return "550 mailbox unavailable"
		}
		return ""
	}})
	h := newHarness(t, srv, func(c *config.Config) { c.EmailMaxAttempts, c.EmailRetryMinutes = 3, 5 })
	bad := enqueue(t, h, "test", "bad@example.com")
	enqueue(t, h, "test", "good@example.com")
	startWorker(t, h)

	for attempt, wait := range []time.Duration{5 * time.Minute, 10 * time.Minute} {
		before := time.Now()
		waitFor(t, "a failed attempt", func() bool {
			return h.Int("SELECT COUNT(*) FROM email_queue WHERE id = ? AND status = 'queued' AND attempts = ?", bad, attempt+1) == 1
		})
		var due db.Time
		if err := h.DB.QueryRow("SELECT scheduled_for FROM email_queue WHERE id = ?", bad).Scan(&due); err != nil {
			t.Fatal(err)
		}
		if early, late := before.Add(wait-time.Minute), time.Now().Add(wait+time.Second); due.Before(early) || due.After(late) {
			t.Errorf("attempt %d: retry due at %v, want about %v from now", attempt+1, due, wait)
		}
		if reason := h.Text("SELECT last_error FROM email_queue WHERE id = ?", bad); !strings.Contains(reason, "mailbox unavailable") {
			t.Errorf("last_error = %q", reason)
		}
		h.Exec("UPDATE email_queue SET scheduled_for = ? WHERE id = ?", db.Now(), bad)
	}
	waitFor(t, "the message to be abandoned", func() bool { return count(h, "failed") == 1 })
	if got := srv.Recipients(); !slices.Equal(got, []string{"good@example.com"}) {
		t.Errorf("delivered to %q", got)
	}
}

func TestOnlyExpiredLeasesAreRequeued(t *testing.T) {
	t.Parallel()
	srv := mailtest.New(t, mailtest.Options{})
	h := newHarness(t, srv)
	expired := enqueue(t, h, "test", "expired@example.com")
	unleased := enqueue(t, h, "test", "unleased@example.com")
	held := enqueue(t, h, "test", "held@example.com")
	hold := func(id int64, until any) {
		h.Exec("UPDATE email_queue SET status = 'sending', worker_id = 'other', lease_expires_at = ? WHERE id = ?", until, id)
	}
	hold(expired, db.Stamp(time.Now().Add(-time.Second)))
	hold(unleased, nil)
	hold(held, db.Stamp(time.Now().Add(time.Hour)))

	stop := startWorker(t, h)
	waitFor(t, "stranded messages", func() bool { return count(h, "sent") == 2 })
	stop()
	if got := srv.Recipients(); !slices.Equal(got, []string{"expired@example.com", "unleased@example.com"}) {
		t.Errorf("delivered to %q", got)
	}
	if h.Text("SELECT status || worker_id FROM email_queue WHERE id = ?", held) != "sendingother" {
		t.Error("took over a message another worker was sending")
	}
}

func TestLeaseIsRenewedDuringASlowSend(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	srv := mailtest.New(t, mailtest.Options{Reply: func(cmd string) string {
		if cmd == "." {
			<-release
		}
		return ""
	}})
	h := newHarness(t, srv, func(c *config.Config) { c.EmailLease = 300 * time.Millisecond })
	enqueue(t, h, "test", "a@example.com")
	startWorker(t, h)
	lease := func() (at db.Time) {
		if err := h.DB.QueryRow("SELECT lease_expires_at FROM email_queue").Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	waitFor(t, "the claim", func() bool { return count(h, "sending") == 1 })
	first := lease()
	waitFor(t, "a renewal past the first lease", func() bool { return lease().After(first.Add(300 * time.Millisecond)) })
	close(release)
	waitFor(t, "delivery", func() bool { return count(h, "sent") == 1 })
}

func TestLostLeaseDoesNotOverwriteTheNewOwner(t *testing.T) {
	t.Parallel()
	reached, release := make(chan struct{}), make(chan struct{})
	srv := mailtest.New(t, mailtest.Options{Reply: func(cmd string) string {
		if cmd == "RCPT TO:<a@example.com>" {
			close(reached)
			<-release
			return "550 no"
		}
		return ""
	}})
	h := newHarness(t, srv)
	enqueue(t, h, "test", "a@example.com")
	stop := startWorker(t, h)
	<-reached
	h.Exec("UPDATE email_queue SET worker_id = 'other'")
	close(release)
	stop()
	if got := h.Text("SELECT status || worker_id FROM email_queue"); got != "sendingother" {
		t.Errorf("row is now %q", got)
	}
}

func TestShutdownRecordsWhatWasSent(t *testing.T) {
	t.Parallel()
	reached, release := make(chan struct{}), make(chan struct{})
	srv := mailtest.New(t, mailtest.Options{Reply: func(cmd string) string {
		if cmd == "." {
			close(reached)
			<-release
		}
		return ""
	}})
	h := newHarness(t, srv)
	enqueue(t, h, "test", "a@example.com")
	enqueue(t, h, "test", "b@example.com")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- h.App.Notify.Run(ctx) }()
	<-reached
	cancel()
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	got := texts(t, h, "SELECT to_address || ' ' || status || ' ' || attempts FROM email_queue ORDER BY id")
	// The second was never tried, so it goes back without using up an attempt.
	if want := []string{"a@example.com sent 1", "b@example.com queued 0"}; !slices.Equal(got, want) {
		t.Errorf("queue = %q, want %q", got, want)
	}
}

func TestConcurrentWorkersSendOnce(t *testing.T) {
	t.Parallel()
	srv := mailtest.New(t, mailtest.Options{})
	h := newHarness(t, srv, func(c *config.Config) { c.EmailBatchSize = 3 })
	for range 30 {
		enqueue(t, h, "test", "a@example.com")
	}
	other := testutil.Start(t, h.Cfg, testutil.OpenDB(t, h.Cfg.DatabasePath))
	startWorker(t, h)
	startWorker(t, other)
	waitFor(t, "delivery", func() bool { return count(h, "sent") == 30 })
	if n := len(srv.Messages()); n != 30 {
		t.Errorf("30 messages were delivered %d times", n)
	}
}

func TestOldFinishedMessagesArePruned(t *testing.T) {
	t.Parallel()
	h := newHarness(t, nil, func(c *config.Config) { c.SMTPHost = "" }) // housekeeping needs no SMTP
	old := db.Stamp(time.Now().AddDate(0, 0, -h.Cfg.EmailRetentionDays-1))
	for _, row := range [][2]string{{"sent", old}, {"failed", old}, {"queued", old}, {"sent", db.Now()}} {
		h.Exec(`INSERT INTO email_queue (to_address, subject, body, status, scheduled_for, created_at)
			VALUES ('a@example.com', 's', 'b', ?, ?, ?)`, row[0], row[1], row[1])
	}
	startWorker(t, h)
	waitFor(t, "pruning", func() bool { return h.Int("SELECT COUNT(*) FROM email_queue") == 2 })
	if count(h, "queued") != 1 || count(h, "sent") != 1 {
		t.Error("pruned the wrong rows")
	}
}

func TestMissingSiteURLIsLoggedAtStartup(t *testing.T) {
	t.Parallel()
	for siteURL, want := range map[string]bool{"": true, "https://videos.example.com": false} {
		h := newHarness(t, nil, func(c *config.Config) { c.SiteURL = siteURL })
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := h.App.Notify.Run(ctx); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(h.Log.String(), "SITE_URL is unset"); got != want {
			t.Errorf("SITE_URL=%q: warned = %v", siteURL, got)
		}
	}
}

func TestUnsubscribe(t *testing.T) {
	t.Parallel()
	const path = "/notifications/unsubscribe"
	h := newHarness(t, nil)
	user := h.CreateUser("a@example.com", roles.Member)
	h.Exec("UPDATE users SET notify_token = 'tok_en-1' WHERE id = ?", user.ID)
	subscribed := func() bool {
		t.Helper()
		on, err := h.App.Notify.Preference(t.Context(), user.ID)
		if err != nil {
			t.Fatal(err)
		}
		return on
	}
	if !subscribed() {
		t.Fatal("members must be subscribed by default")
	}
	c := h.Client() // signed out, and never sends a CSRF token below
	form := func(path, body string) *testutil.Response {
		return c.Do("POST", path, "application/x-www-form-urlencoded", strings.NewReader(body))
	}

	// Mail scanners follow links, so a GET must change nothing.
	page := c.Get(path+"?token=tok_en-1").Want(t, 200)
	if !strings.Contains(page.Text, "Yes, unsubscribe me") || !strings.Contains(page.Text, `value="tok_en-1"`) || !subscribed() {
		t.Errorf("GET changed the preference or lacks the form:\n%s", page.Text)
	}

	if text := form(path, "token=tok_en-1").Want(t, 200).Text; !strings.Contains(text, "will no longer receive") || subscribed() {
		t.Errorf("not unsubscribed:\n%s", text)
	}
	if text := c.Get(path+"?token=tok_en-1").Want(t, 200).Text; !strings.Contains(text, "Already unsubscribed") || subscribed() {
		t.Errorf("GET after unsubscribing:\n%s", text)
	}
	if text := form(path, "token=tok_en-1&resubscribe=1").Want(t, 200).Text; !strings.Contains(text, "subscribed again") || !subscribed() {
		t.Errorf("not resubscribed:\n%s", text)
	}

	// RFC 8058 one-click, in each shape a mail client may send it.
	multipart := "--x\r\nContent-Disposition: form-data; name=\"List-Unsubscribe\"\r\n\r\nOne-Click\r\n--x--\r\n"
	for _, req := range [][2]string{
		{"application/x-www-form-urlencoded", "List-Unsubscribe=One-Click"},
		{"multipart/form-data; boundary=x", multipart},
		{"", ""},
	} {
		if err := h.App.Notify.SetPreference(t.Context(), user.ID, true); err != nil {
			t.Fatal(err)
		}
		c.Do("POST", path+"?token=tok_en-1", req[0], strings.NewReader(req[1])).Want(t, 200)
		if subscribed() {
			t.Errorf("one-click with %q did nothing", req[0])
		}
	}

	h.CreateUser("no-token@example.com", roles.Member)
	for _, token := range []string{"", "wrong", " "} {
		form(path, url.Values{"token": {token}}.Encode()).Want(t, 404)
		if text := c.Get(path+"?token="+url.QueryEscape(token)).Want(t, 404).Text; !strings.Contains(text, "Link not recognised") {
			t.Errorf("token %q:\n%s", token, text)
		}
	}
	form(path+"?token=tok_en-1", "resubscribe=1&x="+strings.Repeat("x", 2<<20)).Want(t, 413)
	form(path+"?token=tok_en-1", "resubscribe=%zz").Want(t, 400)
	if subscribed() {
		t.Error("a rejected request changed the preference")
	}
}

// A message queued by the Python version must go out after the upgrade.
func TestWorkerDeliversMailQueuedByPython(t *testing.T) {
	t.Parallel()
	dump, err := os.ReadFile("../db/testdata/python_final.sql")
	if err != nil {
		t.Fatal(err)
	}
	srv := mailtest.New(t, mailtest.Options{})
	cfg := testutil.Config(t, testutil.WithMail(srv.Host, srv.Port), func(c *config.Config) { c.SMTPTimeout = 5 * time.Second })
	conn := testutil.OpenDB(t, cfg.DatabasePath)
	if _, err := conn.Exec(string(dump)); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(t.Context(), conn); err != nil {
		t.Fatal(err)
	}
	h := testutil.Start(t, cfg, conn)
	startWorker(t, h)
	waitFor(t, "delivery", func() bool { return count(h, "sent") == 1 })
	header, body := srv.Messages()[0].Parse(t)
	from, err := header.AddressList("From")
	if err != nil || from[0].Name != "Legacy Títle" || !strings.Contains(body, "Legacy Owner posted a new video on Legacy Títle.") {
		t.Errorf("From %v, %v\n%s", from, err, body)
	}
	link := strings.Trim(header.Get("List-Unsubscribe"), "<>")
	h.Client().Get(strings.TrimPrefix(link, cfg.SiteURL)).Want(t, 200)
}
