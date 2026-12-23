package mail

import (
	"bytes"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net/mail"
	"strings"
	"time"
	"unicode"

	"github.com/OMG-Software/Atomiser/internal/security"
)

// envelope is a message ready for the wire.
type envelope struct {
	from, to string
	data     []byte
}

// needsUTF8 reports whether an address can only travel over SMTPUTF8.
func (e envelope) needsUTF8() bool {
	return strings.ContainsFunc(e.from+e.to, func(c rune) bool { return c > unicode.MaxASCII })
}

// parseSender reads SMTP_FROM. A display name with unquoted punctuation, as in
// "OMG: Videos <a@b.com>", breaks the standard but is what people write.
func parseSender(s string) (*mail.Address, error) {
	from, err := mail.ParseAddress(s)
	if err == nil {
		return from, nil
	}
	if name, rest, ok := strings.Cut(strings.TrimSpace(s), "<"); ok && strings.HasSuffix(rest, ">") {
		if from, err := mail.ParseAddress("<" + rest); err == nil {
			from.Name = strings.Trim(strings.TrimSpace(name), `"`)
			return from, nil
		}
	}
	return nil, fmt.Errorf("SMTP_FROM: %w", err)
}

// build renders msg. Subjects and site titles are user-controlled, so every
// header value passes through header(), which cannot emit a line break that is
// not a fold.
func (m *Mailer) build(siteTitle string, msg Message) (envelope, error) {
	from, err := parseSender(m.cfg.SMTPFrom)
	if err != nil {
		return envelope{}, err
	}
	to, err := mail.ParseAddress(msg.To)
	if err != nil {
		return envelope{}, fmt.Errorf("recipient address: %w", err)
	}
	if from.Name == "" {
		from.Name = siteTitle
	}
	from.Name = oneLine(from.Name)
	e := envelope{from: addrSpec(from), to: addrSpec(to)}

	var buf bytes.Buffer
	header := func(name, value string) {
		buf.WriteString(name + ": " + fold(len(name)+2, value) + "\r\n")
	}
	header("From", from.String())
	header("To", e.to)
	header("Subject", mime.QEncoding.Encode("utf-8", oneLine(msg.Subject)))
	header("Date", time.Now().Format(time.RFC1123Z))
	header("Message-ID", "<"+security.Token(18)+e.from[strings.LastIndex(e.from, "@"):]+">")
	if msg.UnsubscribeURL != "" {
		// RFC 8058. Clients that understand these show their own unsubscribe
		// control, which keeps bulk mail out of spam folders. The Post header
		// tells them to POST, because our GET only shows a confirmation page.
		header("List-Unsubscribe", "<"+oneLine(msg.UnsubscribeURL)+">")
		header("List-Unsubscribe-Post", "List-Unsubscribe=One-Click")
	}
	header("MIME-Version", "1.0")
	header("Content-Type", "text/plain; charset=utf-8")
	header("Content-Transfer-Encoding", "quoted-printable")
	buf.WriteString("\r\n")

	body := quotedprintable.NewWriter(&buf) // also turns \n into CRLF
	if _, err := body.Write([]byte(strings.ToValidUTF8(msg.Body, "\uFFFD"))); err != nil {
		return envelope{}, err
	}
	if err := body.Close(); err != nil {
		return envelope{}, err
	}
	e.data = buf.Bytes()
	return e, nil
}

// addrSpec returns the bare address with its local part quoted if necessary, so
// it is safe inside the angle brackets of an SMTP command.
func addrSpec(a *mail.Address) string {
	s := (&mail.Address{Address: a.Address}).String()
	return strings.TrimSuffix(strings.TrimPrefix(s, "<"), ">")
}

// oneLine collapses line breaks, control characters and runs of spaces.
func oneLine(s string) string {
	s = strings.Map(func(c rune) rune {
		if unicode.IsControl(c) {
			return ' '
		}
		return c
	}, strings.ToValidUTF8(s, "\uFFFD"))
	return strings.Join(strings.Fields(s), " ")
}

// fold breaks a header value at spaces, aiming for lines of 78 characters at most.
// Encoded subjects can otherwise pass SMTP's hard limit of 998.
func fold(column int, value string) string {
	var out strings.Builder
	for i, word := range strings.Split(value, " ") {
		if i > 0 {
			if column+1+len(word) > 78 {
				out.WriteString("\r\n")
				column = 0
			}
			out.WriteByte(' ')
			column++
		}
		out.WriteString(word)
		column += len(word)
	}
	return out.String()
}
