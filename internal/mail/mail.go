// Package mail is optional outbound email over SMTP. The site works without it,
// so sending is best effort: failures are reported to the caller as values and
// never stop the flow that wanted to send something.
package mail

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"

	"github.com/OMG-Software/Atomiser/internal/config"
)

// Mailer sends mail using the configured SMTP server.
type Mailer struct {
	cfg   *config.Config
	log   *slog.Logger
	roots *x509.CertPool // nil means the system pool; tests trust their own
}

// New returns a Mailer. It is usable, and inert, when SMTP is not configured.
func New(cfg *config.Config, log *slog.Logger) *Mailer {
	m := &Mailer{cfg: cfg, log: log}
	if m.Enabled() {
		if _, err := parseSender(cfg.SMTPFrom); err != nil {
			log.Error("no email can be sent until SMTP_FROM is corrected", "error", err)
		}
	}
	return m
}

// Enabled reports whether SMTP is configured.
func (m *Mailer) Enabled() bool { return m.cfg.MailEnabled() }

// LinksAvailable reports whether a link can be built from configuration alone.
// A working SMTP server is not enough: without SITE_URL there is no trustworthy
// hostname to put in a message.
func (m *Mailer) LinksAvailable() bool { return m.cfg.SiteURL != "" }

// Link builds an absolute URL for an email from SITE_URL, and fails without it.
//
// It deliberately does not fall back to the request's host. The client controls
// the Host header and nginx passes it through, so an attacker could ask for a
// victim's password reset with "Host: evil.test" and have us email the victim a
// genuine token under the attacker's domain. Check LinksAvailable first and
// degrade rather than send.
func (m *Mailer) Link(path string) (string, error) {
	if !m.LinksAvailable() {
		return "", errors.New("SITE_URL is required to build links for outbound email")
	}
	return m.cfg.SiteURL + "/" + strings.TrimLeft(path, "/"), nil
}

// DisplayURL builds an absolute URL to show to the user who made the request.
// Falling back to the request host is safe only because the result goes back to
// whoever supplied it: never put it in an email, use Link.
func (m *Mailer) DisplayURL(r *http.Request, path string) string {
	path = "/" + strings.TrimLeft(path, "/")
	if m.cfg.SiteURL != "" {
		return m.cfg.SiteURL + path
	}
	scheme := "http"
	if r.TLS != nil || (viaLocalProxy(r) && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")) {
		scheme = "https"
	}
	return scheme + "://" + r.Host + path
}

// viaLocalProxy reports whether the connection came over loopback or a unix
// socket, which is the only time proxy headers are believed.
func viaLocalProxy(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	return ip == nil || ip.IsLoopback()
}

// Message is one outbound email.
type Message struct {
	To, Subject, Body string
	UnsubscribeURL    string // adds RFC 8058 headers when set
}

// Send delivers one message now. It logs and returns false on failure.
func (m *Mailer) Send(ctx context.Context, siteTitle string, msg Message) bool {
	if !m.Enabled() || msg.To == "" {
		return false
	}
	if reason, failed := m.SendBatch(ctx, siteTitle, []Message{msg})[0]; failed {
		m.log.Error("sending email failed", "to", msg.To, "subject", msg.Subject, "error", reason)
		return false
	}
	m.log.Info("sent email", "to", msg.To, "subject", msg.Subject)
	return true
}

// SendInvite emails an invite link immediately.
func (m *Mailer) SendInvite(ctx context.Context, to, inviteURL, siteTitle, inviter string, expiresHours int) bool {
	plural := "s"
	if expiresHours == 1 {
		plural = ""
	}
	return m.Send(ctx, siteTitle, Message{
		To:      to,
		Subject: "You have been invited to " + siteTitle,
		Body: fmt.Sprintf(`%s has invited you to join %s.

Create your account here:
%s

This link expires in %d hour%s and can only be used a limited number of times.

If you were not expecting this invitation you can ignore this message.
`, inviter, siteTitle, inviteURL, expiresHours, plural),
	})
}

// PasswordReset returns the reset message, addressed to `to`. It only builds the
// message because resets must be queued: waiting on SMTP inside the request
// would reveal, by its timing, whether the account exists.
func PasswordReset(to, resetURL, siteTitle string, ttlMinutes int) Message {
	return Message{
		To:      to,
		Subject: fmt.Sprintf("Reset your %s password", siteTitle),
		Body: fmt.Sprintf(`Someone asked to reset the password for your %s account.

Set a new password here:
%s

This link expires in %d minutes and can only be used once.

If you did not request this, you can ignore this message - your password has not been changed.
`, siteTitle, resetURL, ttlMinutes),
	}
}
