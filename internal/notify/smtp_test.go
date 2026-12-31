package notify

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/smtp"
	"strings"
	"testing"
	"time"
)

func TestNewSMTPRejectsIncompleteConfig(t *testing.T) {
	cases := map[string]SMTPConfig{
		"no address":          {From: "yacht@example.test"},
		"no from":             {Addr: "smtp.example.test:587"},
		"from not an address": {Addr: "smtp.example.test:587", From: "Acme no-reply"},
		"host only":           {Addr: "smtp.example.test", From: "yacht@example.test"},
		"password only": {
			Addr: "smtp.example.test:587", From: "yacht@example.test",
			Password: "secret",
		},
	}

	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := NewSMTP(cfg); err == nil {
				t.Fatalf("NewSMTP accepted %+v", cfg)
			}
		})
	}
}

func TestNewSMTPAcceptsCompleteConfig(t *testing.T) {
	for name, cfg := range map[string]SMTPConfig{
		"anonymous": {Addr: "smtp.example.test:587", From: "yacht@example.test"},
		"named":     {Addr: "smtp.example.test:587", From: "Acme <no-reply@example.test>"},
		"authenticated": {
			Addr: "smtp.example.test:587", From: "yacht@example.test",
			Username: "user", Password: "secret",
		},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := NewSMTP(cfg); err != nil {
				t.Fatalf("NewSMTP: %v", err)
			}
		})
	}
}

// A From with a name is handed to the relay as its address alone, and kept
// whole in the header. Given "Acme <no-reply@…>" as the envelope sender,
// a relay refuses the message, and with it every sign-in link.
func TestSMTPSendsANamedFromAsItsAddress(t *testing.T) {
	relay := newRelay(t)
	m, err := NewSMTP(SMTPConfig{Addr: relay.addr, From: "Acme <no-reply@example.test>"})
	if err != nil {
		t.Fatalf("NewSMTP: %v", err)
	}
	if err := m.Send(context.Background(), Message{
		To: "amina@example.test", Subject: "Sign in", TextBody: "Your link.",
	}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	got := <-relay.got
	if got.from != "<no-reply@example.test>" {
		t.Errorf("MAIL FROM:%s, want the bare address", got.from)
	}
	for _, want := range []string{
		"From: \"Acme\" <no-reply@example.test>\r\n",
		"\r\nDate: ", "\r\nMessage-ID: <", "@example.test>\r\n",
	} {
		if !strings.Contains(got.data, want) {
			t.Errorf("message lacks %q:\n%s", want, got.data)
		}
	}
}

// Port 465 is TLS from the first byte, as Cloudflare's relay is: a mailer
// that greets it in plain text waits for an answer that never comes.
func TestSMTPOnPort465SpeaksTLSFromTheStart(t *testing.T) {
	m, err := NewSMTP(SMTPConfig{Addr: "smtp.example.test:465", From: "no-reply@example.test"})
	if err != nil {
		t.Fatalf("NewSMTP: %v", err)
	}
	if !m.(*smtpMailer).implicitTLS {
		t.Error("port 465 does not use implicit TLS")
	}
	m, _ = NewSMTP(SMTPConfig{Addr: "smtp.example.test:587", From: "no-reply@example.test"})
	if m.(*smtpMailer).implicitTLS {
		t.Error("port 587 uses implicit TLS; it is STARTTLS's")
	}

	ts := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(ts.Close)
	relay := newRelay(t, func(l net.Listener) net.Listener { return tls.NewListener(l, ts.TLS) })
	m, err = NewSMTP(SMTPConfig{
		Addr: relay.addr, Username: "api_token", Password: "s3cret", From: "Acme <no-reply@example.test>",
	})
	if err != nil {
		t.Fatalf("NewSMTP: %v", err)
	}
	sm := m.(*smtpMailer)
	sm.implicitTLS = true
	sm.tlsConfig = &tls.Config{
		RootCAs:    ts.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs,
		ServerName: "127.0.0.1",
	}
	if err := m.Send(context.Background(), Message{
		To: "amina@example.test", Subject: "Sign in", TextBody: "Your link.",
	}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	got := <-relay.got
	if want := base64.StdEncoding.EncodeToString([]byte("\x00api_token\x00s3cret")); got.auth != "PLAIN "+want {
		t.Errorf("AUTH %q, want PLAIN with the username and password", got.auth)
	}
	if got.from != "<no-reply@example.test>" || !strings.Contains(got.data, "Your link.") {
		t.Errorf("relayed %+v", got)
	}
}

// A relay on the network that takes the connection and says nothing, or stops
// half way, must not hold what waits on the mail: a sign-in, or a background
// job whose loop then does nothing else until a restart.
func TestSMTPIsGivenUpOnWhenTheRelayGoesQuiet(t *testing.T) {
	old := smtpTimeout
	t.Cleanup(func() { smtpTimeout = old })
	for _, implicit := range []bool{false, true} {
		for _, by := range []string{"the caller's deadline", "the caller giving up", "its own timeout"} {
			name := by
			if implicit {
				name += ", port 465"
			}
			t.Run(name, func(t *testing.T) {
				l, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer l.Close()
				taken := make(chan net.Conn, 1)
				go func() {
					if c, err := l.Accept(); err == nil {
						taken <- c
					}
				}()
				m, err := NewSMTP(SMTPConfig{Addr: l.Addr().String(), From: "no-reply@example.test"})
				if err != nil {
					t.Fatal(err)
				}
				m.(*smtpMailer).implicitTLS = implicit

				smtpTimeout = time.Minute
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				want := context.DeadlineExceeded
				switch by {
				case "the caller's deadline":
					ctx, cancel = context.WithTimeout(ctx, 100*time.Millisecond)
					defer cancel()
				case "the caller giving up":
					want = context.Canceled
					time.AfterFunc(100*time.Millisecond, cancel)
				default:
					smtpTimeout = 100 * time.Millisecond
				}
				done := make(chan error, 1)
				go func() {
					done <- m.Send(ctx, Message{To: "amina@example.test", Subject: "Sign in", TextBody: "Your link."})
				}()
				select {
				case err := <-done:
					if !errors.Is(err, want) {
						t.Errorf("Send = %v, want %v", err, want)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("still waiting on the relay after 10s")
				}
				(<-taken).Close()
			})
		}
	}
}

// Off port 465 the mailer is net/smtp's SendMail with a way to stop it. Each
// kind of relay is sent to by both, and has to see and answer the same.
func TestSMTPTreatsARelayAsSendMailDoes(t *testing.T) {
	ts := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(ts.Close)
	for name, tc := range map[string]struct {
		kind  relayKind
		login bool
		// host is the relay's name to the client: PlainAuth trusts this
		// machine with a password in the clear, by three of its names.
		host string
		sent bool
	}{
		"no login, no extensions":         {host: "127.0.0.1", sent: true},
		"a login it does not offer":       {login: true, host: "127.0.0.1"},
		"a login on this machine":         {kind: relayKind{extensions: []string{"AUTH PLAIN"}}, login: true, host: "127.0.0.1", sent: true},
		"a login in the clear":            {kind: relayKind{extensions: []string{"AUTH PLAIN"}}, login: true, host: "0.0.0.0"},
		"one that knows only HELO":        {kind: relayKind{heloOnly: true}, host: "127.0.0.1", sent: true},
		"a login, and it knows only HELO": {kind: relayKind{heloOnly: true}, login: true, host: "0.0.0.0", sent: true},
		"STARTTLS nobody can vouch for": {kind: relayKind{extensions: []string{"STARTTLS", "AUTH PLAIN"}, startTLS: ts.TLS},
			login: true, host: "127.0.0.1"},
	} {
		t.Run(name, func(t *testing.T) {
			try := func(send func(addr string, auth smtp.Auth, cfg SMTPConfig) error) (relayed, error) {
				relay := newRelayWith(t, tc.kind)
				_, port, _ := net.SplitHostPort(relay.addr)
				cfg := SMTPConfig{Addr: net.JoinHostPort(tc.host, port), From: "no-reply@example.test"}
				var auth smtp.Auth
				if tc.login {
					cfg.Username, cfg.Password = "user", "s3cret"
					auth = smtp.PlainAuth("", cfg.Username, cfg.Password, tc.host)
				}
				err := send(cfg.Addr, auth, cfg)
				return <-relay.got, err
			}
			want, wantErr := try(func(addr string, auth smtp.Auth, _ SMTPConfig) error {
				return smtp.SendMail(addr, auth, "no-reply@example.test", []string{"amina@example.test"}, []byte("Your link.\r\n"))
			})
			got, err := try(func(_ string, _ smtp.Auth, cfg SMTPConfig) error {
				m, err := NewSMTP(cfg)
				if err != nil {
					t.Fatal(err)
				}
				return m.Send(context.Background(), Message{To: "amina@example.test", Subject: "Sign in", TextBody: "Your link."})
			})
			if (wantErr == nil) != tc.sent {
				t.Fatalf("SendMail = %v, sent %v: the case is not what it says", wantErr, tc.sent)
			}
			if (err == nil) != (wantErr == nil) || err != nil && err.Error() != "notify: smtp send: "+wantErr.Error() {
				t.Errorf("Send = %v, SendMail = %v", err, wantErr)
			}
			if got.auth != want.auth || got.from != want.from || got.overTLS != want.overTLS || got.helo != want.helo ||
				strings.Contains(got.data, "Your link.") != strings.Contains(want.data, "Your link.") {
				t.Errorf("the relay saw %+v, and from SendMail %+v", got, want)
			}
			if !tc.sent && got.auth != "" {
				t.Errorf("a password went to a relay it was refused for: AUTH %s", got.auth)
			}
		})
	}
}

// A relay that offers STARTTLS is given it, and the login goes inside.
func TestSMTPUsesSTARTTLSWhenItIsOffered(t *testing.T) {
	ts := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(ts.Close)
	relay := newRelayWith(t, relayKind{extensions: []string{"STARTTLS", "AUTH PLAIN"}, startTLS: ts.TLS})
	m, err := NewSMTP(SMTPConfig{
		Addr: relay.addr, Username: "user", Password: "s3cret", From: "no-reply@example.test",
	})
	if err != nil {
		t.Fatal(err)
	}
	m.(*smtpMailer).tlsConfig = &tls.Config{
		RootCAs: ts.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs, ServerName: "127.0.0.1",
	}
	if err := m.Send(context.Background(), Message{
		To: "amina@example.test", Subject: "Sign in", TextBody: "Your link.",
	}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if got := <-relay.got; !got.overTLS || got.auth == "" || !strings.Contains(got.data, "Your link.") {
		t.Errorf("relayed %+v, want it logged in and sent over TLS", got)
	}
}

type relayed struct {
	auth, from, data string
	// overTLS is whether the relay was talking TLS by the end, and helo
	// whether it was greeted with HELO.
	overTLS, helo bool
}

type relay struct {
	addr string
	got  chan relayed
}

// newRelay is just enough of an SMTP server for one message, without
// STARTTLS, recording the login, the envelope sender and the message. wrap,
// when given, wraps its listener (in TLS, say).
func newRelay(t *testing.T, wrap ...func(net.Listener) net.Listener) *relay {
	t.Helper()
	return newRelayWith(t, relayKind{}, wrap...)
}

// relayKind is what a relay can do.
type relayKind struct {
	// extensions are the lines EHLO is answered with, before TLS and after.
	extensions []string
	// startTLS is the certificate it upgrades with.
	startTLS *tls.Config
	// heloOnly is one that does not know EHLO.
	heloOnly bool
}

func newRelayWith(t *testing.T, kind relayKind, wrap ...func(net.Listener) net.Listener) *relay {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { l.Close() })
	addr := l.Addr().String()
	for _, w := range wrap {
		l = w(l)
	}
	r := &relay{addr: addr, got: make(chan relayed, 1)}
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer func() { c.Close() }()
		in := bufio.NewReader(c)
		say := func(s string) { _, _ = c.Write([]byte(s + "\r\n")) }
		say("220 relay.test")
		var msg relayed
		// However it ends, and once: a refusal is a hang-up.
		defer func() { r.got <- msg }()
		for {
			line, err := in.ReadString('\n')
			if err != nil {
				return
			}
			cmd := strings.ToUpper(strings.TrimSpace(line))
			switch {
			case kind.heloOnly && strings.HasPrefix(cmd, "EHLO"):
				say("502 what?")
			case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
				msg.helo = strings.HasPrefix(cmd, "HELO")
				lines := append([]string{"relay.test"}, kind.extensions...)
				for i, l := range lines {
					if i == len(lines)-1 {
						say("250 " + l)
					} else {
						say("250-" + l)
					}
				}
			case cmd == "STARTTLS":
				say("220 go ahead")
				c = tls.Server(c, kind.startTLS)
				in, msg.overTLS = bufio.NewReader(c), true
			case strings.HasPrefix(cmd, "AUTH "):
				msg.auth = strings.TrimSpace(line)[len("AUTH "):]
				say("235 ok")
			case strings.HasPrefix(cmd, "MAIL FROM:"):
				msg.from = strings.TrimSpace(line)[len("MAIL FROM:"):]
				say("250 ok")
			case strings.HasPrefix(cmd, "RCPT TO:"):
				say("250 ok")
			case cmd == "DATA":
				say("354 go on")
				var b strings.Builder
				for {
					l, err := in.ReadString('\n')
					if err != nil || l == ".\r\n" {
						break
					}
					b.WriteString(l)
				}
				msg.data = b.String()
				say("250 queued")
			case cmd == "QUIT":
				say("221 bye")
				return
			default:
				say("250 ok")
			}
		}
	}()
	return r
}
