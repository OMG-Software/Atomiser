package mail

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/smtp"
	"net/textproto"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// cancelGrace is how long an exchange may continue after its context is
// cancelled. Hanging up while the server is deciding whether to accept a message
// would leave us not knowing, and the message would be sent again.
const cancelGrace = 2 * time.Second

// SendBatch delivers messages over one connection and returns an error text per
// failed index. Messages the server accepted are never reported as failed.
//
// A refused message does not stop the batch; losing the connection fails every
// message after it. Acceptance is taken only from the server's reply to each
// message, never from how the session ends: a server that botches QUIT has still
// accepted the mail, and retrying it would deliver everything twice.
func (m *Mailer) SendBatch(ctx context.Context, siteTitle string, msgs []Message) map[int]string {
	failures := map[int]string{}
	failFrom := func(first int, reason string) {
		for i := first; i < len(msgs); i++ {
			failures[i] = reason
		}
	}
	if len(msgs) == 0 {
		return failures
	}
	if !m.Enabled() {
		failFrom(0, "mail is not configured")
		return failures
	}
	s, err := m.connect(ctx)
	if err != nil {
		failFrom(0, "SMTP connection failed: "+err.Error())
		return failures
	}
	defer s.stopWatching()
	defer s.client.Close()

	for i, msg := range msgs {
		if err := ctx.Err(); err != nil {
			failFrom(i, err.Error())
			break
		}
		e, err := m.build(siteTitle, msg)
		if err == nil && e.needsUTF8() && !s.offers("SMTPUTF8") {
			err = errors.New("the mail server does not support non-ASCII addresses")
		}
		if err != nil {
			failures[i] = err.Error()
			continue
		}
		if err := s.deliver(e); err != nil {
			failures[i] = err.Error()
			if !s.recover(err) {
				failFrom(i+1, "connection lost earlier in batch")
				return failures
			}
		}
	}
	if err := s.client.Quit(); err != nil {
		m.log.Warn("SMTP session did not close cleanly; accepted messages are not retried", "error", err)
	}
	return failures
}

type session struct {
	client       *smtp.Client
	stopWatching func() bool
}

// connect opens an authenticated session.
func (m *Mailer) connect(ctx context.Context) (*session, error) {
	dialer := net.Dialer{Timeout: m.cfg.SMTPTimeout}
	raw, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(m.cfg.SMTPHost, strconv.Itoa(m.cfg.SMTPPort)))
	if err != nil {
		return nil, err
	}
	conn := &timedConn{Conn: raw, timeout: m.cfg.SMTPTimeout}
	stop := context.AfterFunc(ctx, func() { conn.finishBy(time.Now().Add(cancelGrace)) })
	client, err := m.handshake(conn)
	if err != nil {
		stop()
		conn.Close()
		return nil, err
	}
	return &session{client, stop}, nil
}

func (m *Mailer) handshake(conn net.Conn) (*smtp.Client, error) {
	tlsConfig := &tls.Config{ServerName: m.cfg.SMTPHost, RootCAs: m.roots}
	remote, helo := conn.RemoteAddr(), heloName(conn.LocalAddr())
	if m.cfg.SMTPSSL {
		conn = tls.Client(conn, tlsConfig)
	}
	client, err := smtp.NewClient(conn, m.cfg.SMTPHost)
	if err != nil {
		return nil, err
	}
	if err := client.Hello(helo); err != nil {
		return nil, err
	}
	if m.cfg.SMTPStartTLS && !m.cfg.SMTPSSL {
		// Carrying on in clear text would let anyone on the path strip the
		// offer and read password reset links.
		if ok, _ := client.Extension("STARTTLS"); !ok {
			return nil, errors.New("the server does not offer STARTTLS (set SMTP_STARTTLS=false to send unencrypted)")
		}
		if err := client.StartTLS(tlsConfig); err != nil {
			return nil, fmt.Errorf("STARTTLS: %w", err)
		}
	}
	if m.cfg.SMTPUsername == "" {
		return client, nil
	}
	if _, encrypted := client.TLSConnectionState(); !encrypted && !isLoopback(remote) {
		return nil, errors.New("refusing to send SMTP credentials over an unencrypted connection; enable SMTP_STARTTLS or SMTP_SSL")
	}
	_, offered := client.Extension("AUTH")
	auth, err := chooseAuth(offered, m.cfg.SMTPUsername, m.cfg.SMTPPassword)
	if err != nil {
		return nil, err
	}
	if err := client.Auth(auth); err != nil {
		return nil, fmt.Errorf("authentication: %w", err)
	}
	return client, nil
}

func (s *session) offers(extension string) bool {
	ok, _ := s.client.Extension(extension)
	return ok
}

// deliver returns nil only once the server has accepted the message.
func (s *session) deliver(e envelope) error {
	if err := s.client.Mail(e.from); err != nil {
		return err
	}
	if err := s.client.Rcpt(e.to); err != nil {
		return err
	}
	w, err := s.client.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(e.data); err != nil {
		return err
	}
	return w.Close()
}

// recover readies the session for another message after err, or reports that the
// connection is no longer usable.
func (s *session) recover(err error) bool {
	var reply *textproto.Error
	const closing = 421
	return errors.As(err, &reply) && reply.Code != closing && s.client.Reset() == nil
}

func isLoopback(addr net.Addr) bool {
	tcp, ok := addr.(*net.TCPAddr)
	return ok && tcp.IP.IsLoopback()
}

// heloName identifies this machine to the server: a full hostname if there is
// one, otherwise an address literal as RFC 5321 asks.
func heloName(local net.Addr) string {
	if name, err := os.Hostname(); err == nil && strings.Contains(name, ".") {
		return name
	}
	tcp, ok := local.(*net.TCPAddr)
	switch {
	case !ok:
		return "localhost"
	case tcp.IP.To4() != nil:
		return "[" + tcp.IP.String() + "]"
	}
	return "[IPv6:" + tcp.IP.String() + "]"
}

// chooseAuth picks a mechanism from the server's AUTH line.
func chooseAuth(offered, username, password string) (smtp.Auth, error) {
	has := map[string]bool{}
	for _, name := range strings.Fields(strings.ToUpper(offered)) {
		has[name] = true
	}
	switch {
	case has["PLAIN"]:
		return plainAuth{username, password}, nil
	case has["LOGIN"]:
		return &loginAuth{answers: []string{username, password}}, nil
	case has["CRAM-MD5"]:
		return smtp.CRAMMD5Auth(username, password), nil
	}
	return nil, fmt.Errorf("the server offers no supported authentication method (offered: %q)", offered)
}

// plainAuth replaces smtp.PlainAuth, which decides whether a connection is local
// from the configured name. handshake has already checked the real address.
type plainAuth struct{ username, password string }

func (a plainAuth) Start(*smtp.ServerInfo) (string, []byte, error) {
	return "PLAIN", []byte("\x00" + a.username + "\x00" + a.password), nil
}

func (plainAuth) Next(_ []byte, more bool) ([]byte, error) {
	if more {
		return nil, errors.New("unexpected challenge")
	}
	return nil, nil
}

// loginAuth implements AUTH LOGIN, which net/smtp lacks. The prompts vary
// between servers but always ask for the username, then the password.
type loginAuth struct{ answers []string }

func (*loginAuth) Start(*smtp.ServerInfo) (string, []byte, error) { return "LOGIN", nil, nil }

func (a *loginAuth) Next(_ []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	if len(a.answers) == 0 {
		return nil, errors.New("unexpected challenge")
	}
	answer := a.answers[0]
	a.answers = a.answers[1:]
	return []byte(answer), nil
}

// timedConn gives every read and write its own timeout, within an optional
// final limit.
type timedConn struct {
	net.Conn
	timeout time.Duration

	mu    sync.Mutex
	limit time.Time
}

func (c *timedConn) Read(p []byte) (int, error) {
	if err := c.extend(); err != nil {
		return 0, err
	}
	return c.Conn.Read(p)
}

func (c *timedConn) Write(p []byte) (int, error) {
	if err := c.extend(); err != nil {
		return 0, err
	}
	return c.Conn.Write(p)
}

func (c *timedConn) extend() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	deadline := time.Now().Add(c.timeout)
	if !c.limit.IsZero() && c.limit.Before(deadline) {
		deadline = c.limit
	}
	return c.SetDeadline(deadline)
}

func (c *timedConn) finishBy(limit time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.limit = limit
	_ = c.SetDeadline(limit) // fails only if the connection is already closed
}
