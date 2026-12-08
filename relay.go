package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/mail"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-sasl"
	"github.com/emersion/go-smtp"
)

type sender interface {
	send(ctx context.Context, mime []byte) error
}

type backend struct {
	cfg   *config
	graph sender
	log   *slog.Logger
	rate  *rateLimiter
}

func (b *backend) NewSession(c *smtp.Conn) (smtp.Session, error) {
	ip := remoteIP(c.Conn().RemoteAddr())
	if !b.cfg.allowed(ip) {
		b.log.Warn("connection refused", "ip", ip.String())
		return nil, &smtp.SMTPError{Code: 554, EnhancedCode: smtp.EnhancedCode{5, 7, 1}, Message: "Client not allowed"}
	}
	return &session{b: b, ip: ip}, nil
}

func remoteIP(a net.Addr) net.IP {
	if t, ok := a.(*net.TCPAddr); ok {
		return t.IP
	}
	host, _, _ := net.SplitHostPort(a.String())
	return net.ParseIP(host)
}

type session struct {
	b    *backend
	ip   net.IP
	user string
	from string
	rcpt []string
}

var (
	errAuthRequired = &smtp.SMTPError{Code: 530, EnhancedCode: smtp.EnhancedCode{5, 7, 0}, Message: "Authentication required"}
	errAuthFailed   = &smtp.SMTPError{Code: 535, EnhancedCode: smtp.EnhancedCode{5, 7, 8}, Message: "Invalid credentials"}
)

func (s *session) AuthMechanisms() []string { return []string{sasl.Plain} }

func (s *session) Auth(mech string) (sasl.Server, error) {
	if mech != sasl.Plain {
		return nil, smtp.ErrAuthUnknownMechanism
	}
	return sasl.NewPlainServer(func(identity, username, password string) error {
		want, ok := s.b.cfg.Users[strings.ToLower(username)]
		// Compare even for unknown users, so timing does not tell which usernames exist.
		if !ok {
			want = "\x00unknown-user-placeholder"
		}
		if subtle.ConstantTimeCompare([]byte(password), []byte(want)) != 1 || !ok || (identity != "" && identity != username) {
			s.b.log.Warn("auth failed", "ip", s.ip.String(), "user", username)
			time.Sleep(time.Second)
			return errAuthFailed
		}
		s.user = strings.ToLower(username)
		return nil
	}), nil
}

func (s *session) Mail(from string, _ *smtp.MailOptions) error {
	if s.user == "" {
		return errAuthRequired
	}
	if !strings.EqualFold(from, s.b.cfg.Mailbox) {
		return &smtp.SMTPError{Code: 550, EnhancedCode: smtp.EnhancedCode{5, 7, 1}, Message: "Sender must be " + s.b.cfg.Mailbox}
	}
	s.from = from
	return nil
}

func (s *session) Rcpt(to string, _ *smtp.RcptOptions) error {
	if s.user == "" {
		return errAuthRequired
	}
	if _, err := mail.ParseAddress(to); err != nil {
		return &smtp.SMTPError{Code: 553, EnhancedCode: smtp.EnhancedCode{5, 1, 3}, Message: "Bad recipient address"}
	}
	s.rcpt = append(s.rcpt, to)
	return nil
}

func (s *session) Data(r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if s.user == "" || s.from == "" {
		return errAuthRequired
	}
	if !s.b.rate.allow(s.user) {
		s.b.log.Warn("rate limit", "user", s.user)
		return &smtp.SMTPError{Code: 451, EnhancedCode: smtp.EnhancedCode{4, 7, 0}, Message: "Too many messages, try again later"}
	}

	msg, err := prepare(raw, s.b.cfg.Mailbox, s.rcpt)
	if err != nil {
		s.b.log.Warn("message refused", "user", s.user, "reason", err.Error())
		return &smtp.SMTPError{Code: 554, EnhancedCode: smtp.EnhancedCode{5, 6, 0}, Message: err.Error()}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	start := time.Now()
	err = s.b.graph.send(ctx, msg)
	logAttrs := []any{"user", s.user, "recipients", len(s.rcpt), "bytes", len(raw), "ms", time.Since(start).Milliseconds()}
	if err != nil {
		s.b.log.Error("send failed", append(logAttrs, "error", err.Error())...)
		var se *sendError
		if errors.As(err, &se) && !se.Temporary {
			return &smtp.SMTPError{Code: 554, EnhancedCode: smtp.EnhancedCode{5, 0, 0}, Message: "Microsoft Graph refused the message"}
		}
		return &smtp.SMTPError{Code: 451, EnhancedCode: smtp.EnhancedCode{4, 4, 0}, Message: "Microsoft Graph unavailable, try again later"}
	}
	s.b.log.Info("sent", logAttrs...)
	return nil
}

func (s *session) Reset() {
	s.from = ""
	s.rcpt = nil
}

func (s *session) Logout() error { return nil }

// prepare checks a message and makes Graph send it to exactly the SMTP envelope recipients.
// Graph takes recipients from the To, Cc and Bcc headers, so envelope recipients missing there are
// added as a Bcc header, and header recipients missing from the envelope are refused.
func prepare(raw []byte, mailbox string, envelope []string) ([]byte, error) {
	if len(envelope) == 0 {
		return nil, errors.New("no recipients")
	}
	m, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return nil, errors.New("unreadable message headers")
	}
	from, err := mail.ParseAddressList(m.Header.Get("From"))
	if err != nil || len(from) != 1 || !strings.EqualFold(from[0].Address, mailbox) {
		return nil, errors.New("From header must be " + mailbox)
	}

	inHeaders := map[string]bool{}
	for _, h := range []string{"To", "Cc", "Bcc"} {
		if m.Header.Get(h) == "" {
			continue
		}
		list, err := m.Header.AddressList(h)
		if err != nil {
			return nil, errors.New("unreadable " + h + " header")
		}
		for _, a := range list {
			inHeaders[strings.ToLower(a.Address)] = true
		}
	}

	inEnvelope := map[string]bool{}
	var extra []string
	for _, r := range envelope {
		k := strings.ToLower(r)
		if inEnvelope[k] {
			continue
		}
		inEnvelope[k] = true
		if !inHeaders[k] {
			extra = append(extra, r)
		}
	}
	for h := range inHeaders {
		if !inEnvelope[h] {
			return nil, errors.New("header recipient not in envelope")
		}
	}
	if len(extra) == 0 {
		return raw, nil
	}
	return append([]byte("Bcc: "+strings.Join(extra, ", ")+"\r\n"), raw...), nil
}

// rateLimiter allows each user a number of messages per minute (fixed window).
type rateLimiter struct {
	limit int
	mu    sync.Mutex
	win   map[string]*window
}

type window struct {
	start time.Time
	count int
}

func newRateLimiter(perMinute int) *rateLimiter {
	return &rateLimiter{limit: perMinute, win: map[string]*window{}}
}

func (r *rateLimiter) allow(user string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	w := r.win[user]
	if w == nil || now.Sub(w.start) >= time.Minute {
		w = &window{start: now}
		r.win[user] = w
	}
	if w.count >= r.limit {
		return false
	}
	w.count++
	return true
}
