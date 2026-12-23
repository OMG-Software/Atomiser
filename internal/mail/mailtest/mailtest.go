// Package mailtest is a small scriptable SMTP server for tests.
package mailtest

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"io"
	"mime/quotedprintable"
	"net"
	"net/http/httptest"
	"net/mail"
	"net/textproto"
	"slices"
	"strings"
	"sync"
	"testing"
)

// Drop, returned from Options.Reply, closes the connection without replying.
const Drop = "DROP"

// Options changes how a Server behaves.
type Options struct {
	// Extensions are the EHLO keywords to offer. STARTTLS is offered only until
	// the connection is encrypted.
	Extensions []string
	// ImplicitTLS encrypts from the first byte.
	ImplicitTLS bool
	// Reply overrides the reply to a command when it returns non-empty. The end
	// of a message body arrives as "." and the greeting as "". It may block.
	Reply func(command string) string
}

// Received is one accepted message.
type Received struct {
	From, To  string // as given in the SMTP envelope
	Raw       string
	Encrypted bool
}

// Parse returns the message's headers and decoded body.
func (r Received) Parse(t testing.TB) (mail.Header, string) {
	t.Helper()
	msg, err := mail.ReadMessage(strings.NewReader(r.Raw))
	if err != nil {
		t.Fatalf("parsing message: %v\n%s", err, r.Raw)
	}
	body, err := io.ReadAll(quotedprintable.NewReader(msg.Body))
	if err != nil {
		t.Fatal(err)
	}
	return msg.Header, string(body)
}

// Server is a running SMTP server.
type Server struct {
	Host string
	Port int
	// Roots verifies the server's certificate, which is valid for Host.
	Roots *x509.CertPool

	opts Options
	tls  *tls.Config

	mu       sync.Mutex
	commands []string
	messages []Received
}

// New starts a server that stops with the test.
func New(t testing.TB, opts Options) *Server {
	t.Helper()
	donor := httptest.NewTLSServer(nil) // for its certificate only
	donor.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{
		Host: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port, Roots: x509.NewCertPool(),
		opts: opts, tls: &tls.Config{Certificates: donor.TLS.Certificates},
	}
	s.Roots.AddCert(donor.Certificate())
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return s
}

// Commands returns every line received outside message bodies.
func (s *Server) Commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.commands)
}

// Messages returns the messages accepted so far.
func (s *Server) Messages() []Received {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.messages)
}

// Recipients returns the envelope recipient of each accepted message, in order.
func (s *Server) Recipients() []string {
	var out []string
	for _, m := range s.Messages() {
		out = append(out, m.To)
	}
	return out
}

func (s *Server) serve(conn net.Conn) {
	defer func() { conn.Close() }()
	encrypted := s.opts.ImplicitTLS
	if encrypted {
		conn = tls.Server(conn, s.tls)
	}
	text := textproto.NewConn(conn)
	// reply sends the scripted reply or the normal one, and reports whether the
	// session carries on.
	reply := func(command, normal string) (sent string, ok bool) {
		if s.opts.Reply != nil {
			if scripted := s.opts.Reply(command); scripted != "" {
				normal = scripted
			}
		}
		return normal, normal != Drop && text.PrintfLine("%s", normal) == nil
	}
	if _, ok := reply("", "220 test ESMTP"); !ok {
		return
	}
	var from, to string
	for {
		line, err := text.ReadLine()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.commands = append(s.commands, line)
		s.mu.Unlock()

		verb, arg, _ := strings.Cut(line, " ")
		normal := "250 OK"
		switch strings.ToUpper(verb) {
		case "EHLO":
			lines := []string{"test"}
			for _, ext := range s.opts.Extensions {
				if ext != "STARTTLS" || !encrypted {
					lines = append(lines, ext)
				}
			}
			normal = ""
			for i, l := range lines {
				if i < len(lines)-1 {
					normal += "250-" + l + "\r\n"
				} else {
					normal += "250 " + l
				}
			}
		case "STARTTLS":
			if _, ok := reply(line, "220 Go ahead"); !ok {
				return
			}
			conn = tls.Server(conn, s.tls)
			text, encrypted = textproto.NewConn(conn), true
			continue
		case "AUTH":
			if strings.EqualFold(arg, "LOGIN") {
				for _, prompt := range []string{"Username:", "Password:"} {
					if text.PrintfLine("334 %s", base64.StdEncoding.EncodeToString([]byte(prompt))) != nil {
						return
					}
					answer, err := text.ReadLine()
					if err != nil {
						return
					}
					s.mu.Lock()
					s.commands = append(s.commands, answer)
					s.mu.Unlock()
				}
			}
			normal = "235 Welcome"
		case "MAIL":
			from = address(line)
		case "RCPT":
			to = address(line)
		case "DATA":
			sent, ok := reply(line, "354 Go ahead")
			if !ok {
				return
			}
			if !strings.HasPrefix(sent, "354") {
				continue
			}
			raw, err := io.ReadAll(text.DotReader())
			if err != nil {
				return
			}
			if sent, ok = reply(".", "250 Accepted"); strings.HasPrefix(sent, "250") {
				s.mu.Lock()
				s.messages = append(s.messages, Received{from, to, string(raw), encrypted})
				s.mu.Unlock()
			}
			if !ok {
				return
			}
			continue
		case "QUIT":
			reply(line, "221 Bye")
			return
		}
		if _, ok := reply(line, normal); !ok {
			return
		}
	}
}

func address(line string) string {
	_, rest, _ := strings.Cut(line, "<")
	return rest[:strings.LastIndex(rest, ">")]
}
