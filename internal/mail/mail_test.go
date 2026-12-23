package mail

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"log/slog"
	"maps"
	"mime"
	"net"
	"net/http/httptest"
	"net/mail"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OMG-Software/Atomiser/internal/config"
	"github.com/OMG-Software/Atomiser/internal/mail/mailtest"
)

// newMailer returns a Mailer for srv that trusts its certificate and, unless
// configured otherwise, talks to it in clear text.
func newMailer(t *testing.T, srv *mailtest.Server, configure ...func(*config.Config)) *Mailer {
	t.Helper()
	cfg := &config.Config{
		SMTPHost: srv.Host, SMTPPort: srv.Port, SMTPFrom: "noreply@example.com",
		SMTPTimeout: 5 * time.Second, SiteURL: "https://videos.example.com",
	}
	for _, f := range configure {
		f(cfg)
	}
	m := New(cfg, slog.New(slog.DiscardHandler))
	m.roots = srv.Roots
	return m
}

func batch(recipients ...string) []Message {
	var msgs []Message
	for _, to := range recipients {
		msgs = append(msgs, Message{To: to, Subject: "s", Body: "b"})
	}
	return msgs
}

func TestLinks(t *testing.T) {
	t.Parallel()
	m := New(&config.Config{SiteURL: "https://videos.example.com"}, slog.New(slog.DiscardHandler))
	for _, path := range []string{"/x?y=1", "x?y=1"} {
		if got, err := m.Link(path); err != nil || got != "https://videos.example.com/x?y=1" {
			t.Errorf("Link(%q) = %q, %v", path, got, err)
		}
	}
	m = New(&config.Config{}, slog.New(slog.DiscardHandler))
	if got, err := m.Link("/x"); err == nil {
		t.Errorf("Link without SITE_URL = %q, want an error", got)
	}
	if m.LinksAvailable() {
		t.Error("LinksAvailable without SITE_URL")
	}
}

func TestDisplayURL(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		siteURL, remote, proto string
		tls                    bool
		want                   string
	}{
		"site url wins":          {siteURL: "https://real.example", remote: "127.0.0.1:1", want: "https://real.example/i"},
		"plain":                  {remote: "127.0.0.1:1", want: "http://asked.example/i"},
		"direct tls":             {remote: "203.0.113.9:1", tls: true, want: "https://asked.example/i"},
		"proxy on loopback":      {remote: "127.0.0.1:1", proto: "https", want: "https://asked.example/i"},
		"proxy on a unix socket": {remote: "@", proto: "https", want: "https://asked.example/i"},
		"forged by a stranger":   {remote: "203.0.113.9:1", proto: "https", want: "http://asked.example/i"},
		"nonsense scheme":        {remote: "127.0.0.1:1", proto: "javascript", want: "http://asked.example/i"},
	} {
		r := httptest.NewRequest("GET", "http://asked.example/", nil)
		r.RemoteAddr = tc.remote
		r.Header.Set("X-Forwarded-Proto", tc.proto)
		if tc.tls {
			r.TLS = &tls.ConnectionState{}
		}
		m := New(&config.Config{SiteURL: tc.siteURL}, slog.New(slog.DiscardHandler))
		if got := m.DisplayURL(r, "/i"); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

func TestMessageFormat(t *testing.T) {
	t.Parallel()
	srv := mailtest.New(t, mailtest.Options{})
	m := newMailer(t, srv)
	body := "Héllo\n.leading dot\n" + strings.Repeat("long ", 60) + "\nlast"
	ok := m.Send(t.Context(), "Vidéos", Message{
		To: "you@example.com", Subject: "Clip: " + strings.Repeat("日本", 90), Body: body,
		UnsubscribeURL: "https://videos.example.com/u?token=abc",
	})
	if !ok || len(srv.Messages()) != 1 {
		t.Fatalf("Send = %v, messages %v", ok, srv.Messages())
	}
	got := srv.Messages()[0]
	if got.From != "noreply@example.com" || got.To != "you@example.com" {
		t.Errorf("envelope %q -> %q", got.From, got.To)
	}
	header, text := got.Parse(t)
	if text != body+"\n" { // the end-of-data marker needs a final line break
		t.Errorf("body = %q", text)
	}
	from, err := header.AddressList("From")
	if err != nil || from[0].Name != "Vidéos" || from[0].Address != "noreply@example.com" {
		t.Errorf("From = %v, %v", from, err)
	}
	subject, err := new(mime.WordDecoder).DecodeHeader(header.Get("Subject"))
	if err != nil || subject != "Clip: "+strings.Repeat("日本", 90) {
		t.Errorf("Subject = %q, %v", subject, err)
	}
	if _, err := header.Date(); err != nil {
		t.Errorf("Date: %v", err)
	}
	if id := header.Get("Message-Id"); !strings.HasPrefix(id, "<") || !strings.HasSuffix(id, "@example.com>") {
		t.Errorf("Message-ID = %q", id)
	}
	if header.Get("List-Unsubscribe") != "<https://videos.example.com/u?token=abc>" ||
		header.Get("List-Unsubscribe-Post") != "List-Unsubscribe=One-Click" {
		t.Errorf("unsubscribe headers: %v", header)
	}
	for _, line := range strings.Split(got.Raw, "\n") {
		if len(line) > 100 { // encoded words are 75 at most and cannot be split
			t.Errorf("line of %d bytes: %q", len(line), line)
		}
	}
}

func TestWireUsesCRLF(t *testing.T) {
	t.Parallel()
	m := New(&config.Config{SMTPFrom: "a@example.com"}, slog.New(slog.DiscardHandler))
	e, err := m.build("Site", Message{To: "b@example.com", Subject: "s", Body: "one\ntwo\r\nthree\rfour"})
	if err != nil {
		t.Fatal(err)
	}
	if rest := strings.ReplaceAll(string(e.data), "\r\n", ""); strings.ContainsAny(rest, "\r\n") {
		t.Errorf("bare CR or LF in %q", e.data)
	}
	if strings.Contains(string(e.data), "List-Unsubscribe") {
		t.Error("transactional mail offers to unsubscribe")
	}
}

func TestFromKeepsConfiguredName(t *testing.T) {
	t.Parallel()
	m := New(&config.Config{SMTPFrom: "Film Club <club@example.com>"}, slog.New(slog.DiscardHandler))
	e, err := m.build("Site title", batch("b@example.com")[0])
	if err != nil || !strings.HasPrefix(string(e.data), "From: \"Film Club\" <club@example.com>\r\n") {
		t.Errorf("%q, %v", e.data, err)
	}
}

// Python took these addresses, so a site may have one in its settings.
func TestSenderToleratesUnquotedPunctuation(t *testing.T) {
	for from, want := range map[string]string{
		"OMG: Videos <a@b.com>":    "OMG: Videos",
		"Clips, etc. <a@b.com>":    "Clips, etc.",
		`"Quoted: Name" <a@b.com>`: "Quoted: Name",
		"a@b.com":                  "",
		"Two <x@y.com> <a@b.com>":  "error",
		"no address":               "error",
		"Name\r\nBcc: x <a@b.com>": "Name\r\nBcc: x", // build cleans it
	} {
		got, err := parseSender(from)
		if err != nil {
			got = &mail.Address{Name: "error", Address: "a@b.com"}
		}
		if got.Name != want || got.Address != "a@b.com" {
			t.Errorf("%q: %+v, %v", from, got, err)
		}
	}
	var logs bytes.Buffer
	New(&config.Config{SMTPHost: "h", SMTPFrom: "no address"}, slog.New(slog.NewTextHandler(&logs, nil)))
	if !strings.Contains(logs.String(), "SMTP_FROM") {
		t.Error("an unusable sender is not reported at startup")
	}
}

func TestHeadersCannotBeInjected(t *testing.T) {
	t.Parallel()
	const evil = "x\r\nBcc: victim@example.com\r\n\r\nforged\u2028\x00é"
	m := New(&config.Config{SMTPFrom: "a@example.com"}, slog.New(slog.DiscardHandler))
	for _, suffix := range []string{"", strings.Repeat(" pad", 40)} {
		e, err := m.build(evil+suffix, Message{
			To: "b@example.com", Subject: evil + suffix, Body: "real", UnsubscribeURL: "https://e.example/\r\nBcc: v@example.com",
		})
		if err != nil {
			t.Fatal(err)
		}
		header, body := mailtest.Received{Raw: string(e.data)}.Parse(t)
		if body != "real" || header.Get("Bcc") != "" || len(header) != 10 {
			t.Errorf("injected: %q", e.data)
		}
		subject, err := new(mime.WordDecoder).DecodeHeader(header.Get("Subject"))
		if err != nil || strings.ContainsAny(subject, "\r\n\x00\u2028") {
			t.Errorf("Subject decodes to %q, %v", subject, err)
		}
	}
	for _, to := range []string{"b@example.com\r\nRCPT TO:<v@example.com>", "b@example.com, c@example.com", "", "nobody"} {
		if _, err := m.build("Site", Message{To: to}); err == nil {
			t.Errorf("recipient %q accepted", to)
		}
	}
	e, err := m.build("Site", Message{To: `"a> NOTIFY=NEVER"@example.com`})
	if err != nil || e.to != `"a> NOTIFY=NEVER"@example.com` {
		t.Errorf("quoted local part became %q, %v", e.to, err)
	}
}

func TestRejectedMessageDoesNotStopTheBatch(t *testing.T) {
	t.Parallel()
	for name, reject := range map[string]func(string) string{
		"recipient": func(cmd string) string {
			if cmd == "RCPT TO:<bad@example.com>" {
				return "550 no such mailbox"
			}
			return ""
		},
		"content": func() func(string) string {
			bodies := 0
			return func(cmd string) string {
				if cmd == "." {
					if bodies++; bodies == 2 {
						return "554 looks like spam"
					}
				}
				return ""
			}
		}(),
	} {
		srv := mailtest.New(t, mailtest.Options{Reply: reject})
		msgs := append(batch("a@example.com", "bad@example.com", "c@example.com"), Message{To: "not an address"})
		failures := newMailer(t, srv).SendBatch(t.Context(), "Site", msgs)
		if got := slices.Sorted(maps.Keys(failures)); !slices.Equal(got, []int{1, 3}) {
			t.Errorf("%s: failures = %v", name, failures)
		}
		if got := srv.Recipients(); !slices.Equal(got, []string{"a@example.com", "c@example.com"}) {
			t.Errorf("%s: delivered to %v", name, got)
		}
		if !slices.Contains(srv.Commands(), "RSET") {
			t.Errorf("%s: session was not reset", name)
		}
	}
}

func TestLostConnectionFailsOnlyWhatWasNotAccepted(t *testing.T) {
	t.Parallel()
	for _, reply := range []string{mailtest.Drop, "421 shutting down"} {
		bodies := 0
		srv := mailtest.New(t, mailtest.Options{Reply: func(cmd string) string {
			if cmd == "." {
				if bodies++; bodies == 2 {
					return reply
				}
			}
			return ""
		}})
		failures := newMailer(t, srv).SendBatch(t.Context(), "Site",
			batch("a@example.com", "b@example.com", "c@example.com", "d@example.com"))
		if got := slices.Sorted(maps.Keys(failures)); !slices.Equal(got, []int{1, 2, 3}) {
			t.Errorf("%s: failures = %v", reply, failures)
		}
		if got := srv.Recipients(); !slices.Equal(got, []string{"a@example.com"}) {
			t.Errorf("%s: delivered to %v", reply, got)
		}
	}
}

func TestBadQuitDoesNotFailAcceptedMessages(t *testing.T) {
	t.Parallel()
	for _, reply := range []string{"451 closing failed", mailtest.Drop} {
		srv := mailtest.New(t, mailtest.Options{Reply: func(cmd string) string {
			if cmd == "QUIT" {
				return reply
			}
			return ""
		}})
		m := newMailer(t, srv)
		if failures := m.SendBatch(t.Context(), "Site", batch("a@example.com", "b@example.com")); len(failures) != 0 {
			t.Errorf("%s: accepted messages reported as failed: %v", reply, failures)
		}
		if !m.Send(t.Context(), "Site", batch("c@example.com")[0]) {
			t.Errorf("%s: Send reported failure for an accepted message", reply)
		}
		if got := len(srv.Messages()); got != 3 {
			t.Errorf("%s: %d messages accepted", reply, got)
		}
	}
}

func TestNoServer(t *testing.T) {
	t.Parallel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	m := New(&config.Config{SMTPHost: "127.0.0.1", SMTPPort: port, SMTPFrom: "a@example.com", SMTPTimeout: time.Second},
		slog.New(slog.DiscardHandler))
	if failures := m.SendBatch(t.Context(), "Site", batch("a@example.com", "b@example.com")); len(failures) != 2 {
		t.Errorf("failures = %v", failures)
	}
}

func TestNotConfigured(t *testing.T) {
	t.Parallel()
	m := New(&config.Config{SMTPHost: "smtp.example.com"}, slog.New(slog.DiscardHandler)) // no SMTP_FROM
	if m.Enabled() || m.Send(t.Context(), "Site", batch("a@example.com")[0]) {
		t.Error("sent without configuration")
	}
	if failures := m.SendBatch(t.Context(), "Site", batch("a@example.com")); len(failures) != 1 {
		t.Errorf("failures = %v", failures)
	}
}

func TestEncryption(t *testing.T) {
	t.Parallel()
	startTLS := func(c *config.Config) { c.SMTPStartTLS = true }
	implicit := func(c *config.Config) { c.SMTPSSL, c.SMTPStartTLS = true, true }
	offer := mailtest.Options{Extensions: []string{"STARTTLS"}}

	for name, tc := range map[string]struct {
		opts      mailtest.Options
		configure func(*config.Config)
		untrusted bool
		wantErr   string // empty means delivered over TLS
	}{
		"starttls":                 {opts: offer, configure: startTLS},
		"implicit":                 {opts: mailtest.Options{ImplicitTLS: true}, configure: implicit},
		"starttls not offered":     {configure: startTLS, wantErr: "does not offer STARTTLS"},
		"untrusted certificate":    {opts: offer, configure: startTLS, untrusted: true, wantErr: "certificate"},
		"implicit, untrusted":      {opts: mailtest.Options{ImplicitTLS: true}, configure: implicit, untrusted: true, wantErr: "certificate"},
		"certificate for another":  {opts: offer, configure: func(c *config.Config) { startTLS(c); c.SMTPHost = "localhost" }, wantErr: "certificate"},
		"starttls refused halfway": {opts: mailtest.Options{Extensions: []string{"STARTTLS"}, Reply: refuse("STARTTLS")}, configure: startTLS, wantErr: "STARTTLS"},
	} {
		srv := mailtest.New(t, tc.opts)
		m := newMailer(t, srv, tc.configure, withLogin)
		if tc.untrusted {
			m.roots = nil
		}
		if tc.wantErr == "" {
			srv = mailtest.New(t, mailtest.Options{
				ImplicitTLS: tc.opts.ImplicitTLS, Extensions: append(tc.opts.Extensions, "AUTH PLAIN")})
			m = newMailer(t, srv, tc.configure, withLogin)
		}
		failures := m.SendBatch(t.Context(), "Site", batch("a@example.com"))
		if tc.wantErr == "" {
			if len(failures) != 0 || len(srv.Messages()) != 1 || !srv.Messages()[0].Encrypted {
				t.Errorf("%s: failures %v, messages %v", name, failures, srv.Messages())
			}
			continue
		}
		if !strings.Contains(failures[0], tc.wantErr) {
			t.Errorf("%s: %q, want %q", name, failures[0], tc.wantErr)
		}
		for _, cmd := range srv.Commands() {
			if strings.HasPrefix(cmd, "AUTH") || strings.HasPrefix(cmd, "MAIL") {
				t.Errorf("%s: sent %q in clear text", name, cmd)
			}
		}
	}
}

func refuse(verb string) func(string) string {
	return func(cmd string) string {
		if strings.HasPrefix(cmd, verb) {
			return "454 not now"
		}
		return ""
	}
}

func withLogin(c *config.Config) { c.SMTPUsername, c.SMTPPassword = "user", "pass word" }

func TestAuthentication(t *testing.T) {
	t.Parallel()
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	for name, tc := range map[string]struct {
		extensions []string
		reply      func(string) string
		want       []string // consecutive commands; nil means failure
	}{
		"plain preferred": {extensions: []string{"AUTH LOGIN PLAIN"}, want: []string{"AUTH PLAIN " + b64("\x00user\x00pass word")}},
		"login only":      {extensions: []string{"AUTH LOGIN"}, want: []string{"AUTH LOGIN", b64("user"), b64("pass word")}},
		"nothing usable":  {extensions: []string{"AUTH GSSAPI"}},
		"not offered":     {},
		"wrong password":  {extensions: []string{"AUTH PLAIN"}, reply: refuse("AUTH")},
	} {
		srv := mailtest.New(t, mailtest.Options{Extensions: tc.extensions, Reply: tc.reply})
		failures := newMailer(t, srv, withLogin).SendBatch(t.Context(), "Site", batch("a@example.com"))
		if tc.want == nil {
			if len(failures) != 1 || len(srv.Messages()) != 0 {
				t.Errorf("%s: failures %v", name, failures)
			}
			continue
		}
		if len(failures) != 0 || !strings.Contains(strings.Join(srv.Commands(), "\n"), strings.Join(tc.want, "\n")) {
			t.Errorf("%s: failures %v, commands %q", name, failures, srv.Commands())
		}
	}
}

func TestOnlyLoopbackMayAuthenticateInClear(t *testing.T) {
	t.Parallel()
	for ip, want := range map[string]bool{"127.0.0.1": true, "::1": true, "10.0.0.5": false, "203.0.113.9": false} {
		if got := isLoopback(&net.TCPAddr{IP: net.ParseIP(ip)}); got != want {
			t.Errorf("isLoopback(%s) = %v", ip, got)
		}
	}
}

func TestNonASCIIAddressNeedsServerSupport(t *testing.T) {
	t.Parallel()
	for _, supported := range []bool{false, true} {
		var opts mailtest.Options
		if supported {
			opts.Extensions = []string{"SMTPUTF8"}
		}
		srv := mailtest.New(t, opts)
		failures := newMailer(t, srv).SendBatch(t.Context(), "Site", batch("jösé@example.com", "b@example.com"))
		if _, failed := failures[0]; failed == supported || len(failures) > 1 {
			t.Errorf("supported=%v: failures = %v", supported, failures)
		}
	}
}

func TestStalledServerTimesOut(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	defer close(release)
	srv := mailtest.New(t, mailtest.Options{Reply: func(string) string { <-release; return mailtest.Drop }})
	m := newMailer(t, srv, func(c *config.Config) { c.SMTPTimeout = 50 * time.Millisecond })
	if failures := m.SendBatch(t.Context(), "Site", batch("a@example.com")); !strings.Contains(failures[0], "timeout") {
		t.Errorf("failures = %v", failures)
	}
}

func TestCancellation(t *testing.T) {
	t.Parallel()

	t.Run("lets the server answer for the message in flight", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		srv := mailtest.New(t, mailtest.Options{Reply: func(cmd string) string {
			if cmd == "." {
				cancel()
			}
			return ""
		}})
		failures := newMailer(t, srv).SendBatch(ctx, "Site", batch("a@example.com", "b@example.com"))
		if _, failed := failures[0]; failed || len(failures) != 1 || len(srv.Messages()) != 1 {
			t.Errorf("failures = %v, delivered to %v", failures, srv.Recipients())
		}
	})

	t.Run("does not wait out the full timeout", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		release := make(chan struct{})
		defer close(release)
		srv := mailtest.New(t, mailtest.Options{Reply: func(string) string { cancel(); <-release; return mailtest.Drop }})
		m := newMailer(t, srv, func(c *config.Config) { c.SMTPTimeout = time.Hour })
		if failures := m.SendBatch(ctx, "Site", batch("a@example.com")); len(failures) != 1 {
			t.Errorf("failures = %v", failures)
		}
	})
}

func TestInviteAndReset(t *testing.T) {
	t.Parallel()
	srv := mailtest.New(t, mailtest.Options{})
	m := newMailer(t, srv)
	if !m.SendInvite(t.Context(), "a@example.com", "https://v.example/i/tok", "Site", "Sam", 1) ||
		!m.SendInvite(t.Context(), "a@example.com", "https://v.example/i/tok", "Site", "Sam", 48) {
		t.Fatal("invite not sent")
	}
	for i, want := range []string{"expires in 1 hour and", "expires in 48 hours and"} {
		header, body := srv.Messages()[i].Parse(t)
		if header.Get("Subject") != "You have been invited to Site" || !strings.Contains(body, want) ||
			!strings.Contains(body, "Sam has invited you to join Site.") || !strings.Contains(body, "https://v.example/i/tok\n") {
			t.Errorf("%v\n%s", header, body)
		}
	}
	reset := PasswordReset("a@example.com", "https://v.example/r/tok", "Site", 60)
	if reset.To != "a@example.com" || reset.Subject != "Reset your Site password" ||
		!strings.Contains(reset.Body, "https://v.example/r/tok\n") || !strings.Contains(reset.Body, "60 minutes") {
		t.Errorf("%+v", reset)
	}
}
