package notify

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"strings"
	"time"
)

// SMTPConfig describes an SMTP relay.
type SMTPConfig struct {
	Addr     string // host:port
	Username string
	Password string
	From     string
}

// NewSMTP returns a Mailer that sends through an SMTP relay.
//
// Configuration is validated here rather than at first send, because the first
// send is a sign-in attempt — and a relay misconfiguration discovered then
// looks to the operator like sign-in being broken.
func NewSMTP(cfg SMTPConfig) (Mailer, error) {
	var errs []error
	if cfg.Addr == "" {
		errs = append(errs, errors.New("notify: SMTP address is required"))
	} else if _, _, err := net.SplitHostPort(cfg.Addr); err != nil {
		errs = append(errs, fmt.Errorf("notify: SMTP address must be host:port: %w", err))
	}
	// From may carry a name, "Acme <no-reply@example.com>", as a From
	// header does. The relay is handed only the address: given the whole of
	// it, a relay refuses every message, and every sign-in with it.
	var from *mail.Address
	if cfg.From == "" {
		errs = append(errs, errors.New("notify: SMTP from address is required"))
	} else if a, err := mail.ParseAddress(cfg.From); err != nil {
		errs = append(errs, fmt.Errorf("notify: SMTP from address %q is not an address, or a name and an address in <>: %w", cfg.From, err))
	} else {
		from = a
	}
	// A password with no username is a configuration slip that would otherwise
	// silently send unauthenticated.
	if cfg.Password != "" && cfg.Username == "" {
		errs = append(errs, errors.New("notify: SMTP password set without a username"))
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	_, port, _ := net.SplitHostPort(cfg.Addr)
	return &smtpMailer{cfg: cfg, from: from, now: time.Now, implicitTLS: port == "465"}, nil
}

type smtpMailer struct {
	cfg  SMTPConfig
	from *mail.Address
	now  func() time.Time

	// implicitTLS is port 465's way: TLS from the first byte, rather than
	// STARTTLS after the greeting. Some relays offer only this one
	// (Cloudflare's), and to them a plain connection is never answered.
	implicitTLS bool
	// tlsConfig is nil but in tests, which trust their own relay.
	tlsConfig *tls.Config
}

// smtpTimeout bounds a send, from the dial to the relay's goodbye, which
// net/smtp's own SendMail leaves unbounded: a sign-in waits on it, and so do
// background jobs. A variable so a test need not wait.
var smtpTimeout = time.Minute

func (m *smtpMailer) Send(ctx context.Context, msg Message) error {
	if err := msg.Validate(); err != nil {
		return err
	}

	host, _, err := net.SplitHostPort(m.cfg.Addr)
	if err != nil {
		return fmt.Errorf("notify: smtp address: %w", err)
	}

	var auth smtp.Auth
	if m.cfg.Username != "" {
		auth = smtp.PlainAuth("", m.cfg.Username, m.cfg.Password, host)
	}

	ctx, cancel := context.WithTimeout(ctx, smtpTimeout)
	defer cancel()
	if err := m.send(ctx, host, auth, msg); err != nil {
		if ctx.Err() != nil {
			// The connection was closed under it; this is why.
			err = ctx.Err()
		}
		return fmt.Errorf("notify: smtp send: %w", err)
	}
	return nil
}

// send is net/smtp's SendMail, over a connection that ends with ctx and, on
// port 465, is TLS from the start. Otherwise the relay is asked for STARTTLS
// and given it when it offers it; when it does not, PlainAuth refuses to put
// the password on the wire, unless the relay is this machine.
func (m *smtpMailer) send(ctx context.Context, host string, auth smtp.Auth, msg Message) error {
	cfg := m.tlsConfig
	if cfg == nil {
		cfg = &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	}
	raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", m.cfg.Addr)
	if err != nil {
		return err
	}
	// Closed when ctx ends, which ends whatever read or write is waiting.
	defer context.AfterFunc(ctx, func() { raw.Close() })()
	greeted := &heloConn{Conn: raw}
	var conn net.Conn = greeted
	if m.implicitTLS {
		conn = tls.Client(raw, cfg)
	}
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		conn.Close()
		return err
	}
	defer c.Close()
	if !m.implicitTLS {
		if err := c.Hello("localhost"); err != nil {
			return err
		}
		if ok, _ := c.Extension("STARTTLS"); ok {
			if err := c.StartTLS(cfg); err != nil {
				return err
			}
		}
		// A relay that knows only HELO names no extensions, and SendMail sends
		// to it without logging in.
		if greeted.helo {
			auth = nil
		} else if ok, _ := c.Extension("AUTH"); auth != nil && !ok {
			return errors.New("smtp: server doesn't support AUTH")
		}
	}
	if auth != nil {
		if err := c.Auth(auth); err != nil {
			return err
		}
	}
	if err := c.Mail(m.from.Address); err != nil {
		return err
	}
	if err := c.Rcpt(msg.To); err != nil {
		return err
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(m.wire(msg)); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.Quit()
}

// heloConn notices that the relay refused EHLO and was greeted with HELO
// instead, which net/smtp keeps to itself.
type heloConn struct {
	net.Conn
	helo bool
}

func (c *heloConn) Write(p []byte) (int, error) {
	if bytes.HasPrefix(p, []byte("HELO ")) {
		c.helo = true
	}
	return c.Conn.Write(p)
}

// wire builds the RFC 5322 message.
//
// Headers are written explicitly rather than with a template so that a newline
// in a subject cannot inject one: header injection through a display name is
// the classic mail bug. Date and Message-ID are there because mail without
// them is mail many providers file as spam, and a sign-in link in spam is a
// sign-in that does not work. The body is multipart/alternative, text then
// HTML, for the same reason the HTTP transports send both; with attachments,
// that is the first part of a multipart/mixed, and each file a part after
// it, in base64.
func (m *smtpMailer) wire(msg Message) []byte {
	var b strings.Builder
	b.WriteString("From: " + sanitizeHeader(m.from.String()) + "\r\n")
	b.WriteString("To: " + sanitizeHeader(msg.To) + "\r\n")
	if msg.ReplyTo != "" {
		b.WriteString("Reply-To: " + sanitizeHeader(msg.ReplyTo) + "\r\n")
	}
	b.WriteString("Subject: " + mime.QEncoding.Encode("utf-8", sanitizeHeader(msg.Subject)) + "\r\n")
	b.WriteString("Date: " + m.now().Format(time.RFC1123Z) + "\r\n")
	b.WriteString("Message-ID: " + messageID(m.from.Address) + "\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	if len(msg.Attachments) == 0 {
		writeAlternative(&b, msg)
		return []byte(b.String())
	}
	mixed := "yacht-" + randomHex()
	b.WriteString(`Content-Type: multipart/mixed; boundary="` + mixed + `"` + "\r\n\r\n")
	b.WriteString("--" + mixed + "\r\n")
	writeAlternative(&b, msg)
	for _, a := range msg.Attachments {
		name := mime.QEncoding.Encode("utf-8", sanitizeHeader(a.Filename))
		b.WriteString("--" + mixed + "\r\n")
		b.WriteString("Content-Type: " + sanitizeHeader(a.contentType()) + `; name="` + name + `"` + "\r\n")
		b.WriteString(`Content-Disposition: attachment; filename="` + name + `"` + "\r\n")
		b.WriteString("Content-Transfer-Encoding: base64\r\n\r\n")
		// RFC 2045 keeps a base64 line to 76 characters.
		enc := base64.StdEncoding.EncodeToString(a.Data)
		for len(enc) > 76 {
			b.WriteString(enc[:76] + "\r\n")
			enc = enc[76:]
		}
		b.WriteString(enc + "\r\n")
	}
	b.WriteString("--" + mixed + "--\r\n")
	return []byte(b.String())
}

// writeAlternative writes the Content-Type header and body of the message's
// text and HTML as one multipart/alternative.
func writeAlternative(b *strings.Builder, msg Message) {
	boundary := "yacht-" + randomHex()
	b.WriteString(`Content-Type: multipart/alternative; boundary="` + boundary + `"` + "\r\n")
	b.WriteString("\r\n")
	for _, part := range []struct{ kind, body string }{
		{"text/plain", msg.Text()},
		{"text/html", msg.HTML()},
	} {
		b.WriteString("--" + boundary + "\r\n")
		b.WriteString("Content-Type: " + part.kind + "; charset=utf-8\r\n")
		b.WriteString("Content-Transfer-Encoding: quoted-printable\r\n\r\n")
		var qp strings.Builder
		w := quotedprintable.NewWriter(&qp)
		_, _ = w.Write([]byte(part.body))
		_ = w.Close()
		b.WriteString(qp.String() + "\r\n")
	}
	b.WriteString("--" + boundary + "--\r\n")
}

func randomHex() string {
	var buf [12]byte
	_, _ = rand.Read(buf[:])
	return hex.EncodeToString(buf[:])
}

func sanitizeHeader(s string) string {
	return strings.NewReplacer("\r", "", "\n", "").Replace(s)
}

// messageID is a fresh Message-ID on the sender's own domain, as RFC 5322
// asks: random, so no two messages share one.
func messageID(from string) string {
	var buf [16]byte
	_, _ = rand.Read(buf[:])
	domain := "localhost"
	if at := strings.LastIndexByte(from, '@'); at >= 0 && at < len(from)-1 {
		domain = from[at+1:]
	}
	return "<" + hex.EncodeToString(buf[:]) + "@" + sanitizeHeader(domain) + ">"
}
