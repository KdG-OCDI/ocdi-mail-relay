package main

import (
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/smtp"
	"strings"
	"sync"
	"testing"

	gosmtp "github.com/emersion/go-smtp"
)

const (
	mailbox  = "research-noreply@kdg.be"
	user     = "keycloak"
	password = "a-long-test-password-123"
)

// fakeGraph plays Entra (token) and Graph (sendMail) and records what it got.
type fakeGraph struct {
	mu       sync.Mutex
	status   int
	tokens   int
	messages []string
	paths    []string
}

func (f *fakeGraph) handler(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.HasSuffix(r.URL.Path, "/token"):
		_ = r.ParseForm()
		if r.Form.Get("grant_type") != "client_credentials" || r.Form.Get("client_secret") != "secret" {
			http.Error(w, `{"error":"invalid_client","error_description":"bad secret"}`, http.StatusUnauthorized)
			return
		}
		f.tokens++
		_, _ = io.WriteString(w, `{"access_token":"tok","expires_in":3600}`)
	case strings.HasSuffix(r.URL.Path, "/sendMail"):
		if r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("Content-Type") != "text/plain" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		mime, err := base64.StdEncoding.DecodeString(string(body))
		if err != nil {
			http.Error(w, `{"error":{"code":"ErrorMimeContentInvalidBase64String","message":"bad"}}`, http.StatusBadRequest)
			return
		}
		f.paths = append(f.paths, r.URL.EscapedPath())
		if f.status != 0 {
			http.Error(w, `{"error":{"code":"Busy","message":"try later"}}`, f.status)
			return
		}
		f.messages = append(f.messages, string(mime))
		w.WriteHeader(http.StatusAccepted)
	default:
		http.NotFound(w, r)
	}
}

func startRelay(t *testing.T, mutate func(*config)) (string, *fakeGraph) {
	t.Helper()
	fg := &fakeGraph{}
	gs := httptest.NewServer(http.HandlerFunc(fg.handler))
	t.Cleanup(gs.Close)

	cfg, err := loadConfig([]string{
		"TENANT_ID=tenant", "CLIENT_ID=client", "CLIENT_SECRET=secret", "MAILBOX=" + mailbox,
		"SMTP_USER_KEYCLOAK=" + password,
		"TOKEN_URL=" + gs.URL + "/tenant/token", "GRAPH_URL=" + gs.URL + "/v1.0",
	})
	if err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(cfg)
	}
	s := gosmtp.NewServer(&backend{cfg: cfg, graph: newGraphClient(cfg), log: slog.New(slog.NewTextHandler(io.Discard, nil)), rate: newRateLimiter(cfg.RatePerMinute)})
	s.Domain = "test"
	s.MaxMessageBytes = cfg.MaxBytes
	s.MaxRecipients = cfg.MaxRcpts
	s.AllowInsecureAuth = true
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.Serve(l) }()
	t.Cleanup(func() { _ = s.Close() })
	return l.Addr().String(), fg
}

func msg(from, to string) []byte {
	return []byte("From: KdG Research <" + from + ">\r\nTo: " + to + "\r\nSubject: Test\r\n\r\nHello\r\n")
}

func sendMail(addr, pass, from string, to []string, body []byte) error {
	return smtp.SendMail(addr, smtp.PlainAuth("", user, pass, "127.0.0.1"), from, to, body)
}

func TestSendsThroughGraph(t *testing.T) {
	addr, fg := startRelay(t, nil)
	if err := sendMail(addr, password, mailbox, []string{"a@example.com"}, msg(mailbox, "a@example.com")); err != nil {
		t.Fatal(err)
	}
	if len(fg.messages) != 1 || !strings.Contains(fg.messages[0], "Subject: Test") {
		t.Fatalf("graph got %q", fg.messages)
	}
	if fg.paths[0] != "/v1.0/users/research-noreply@kdg.be/sendMail" {
		t.Fatalf("path %q", fg.paths[0])
	}
	// The token is cached.
	if err := sendMail(addr, password, mailbox, []string{"a@example.com"}, msg(mailbox, "a@example.com")); err != nil {
		t.Fatal(err)
	}
	if fg.tokens != 1 {
		t.Fatalf("tokens fetched: %d", fg.tokens)
	}
}

func TestEnvelopeOnlyRecipientBecomesBcc(t *testing.T) {
	addr, fg := startRelay(t, nil)
	if err := sendMail(addr, password, mailbox, []string{"a@example.com", "hidden@example.com"}, msg(mailbox, "a@example.com")); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(fg.messages[0], "Bcc: hidden@example.com\r\n") {
		t.Fatalf("no Bcc added: %q", fg.messages[0])
	}
}

func TestRefusals(t *testing.T) {
	cases := []struct {
		name   string
		pass   string
		from   string
		to     []string
		body   []byte
		mutate func(*config)
		code   string
	}{
		{"wrong password", "wrong-password-xxxxxxx", mailbox, []string{"a@example.com"}, msg(mailbox, "a@example.com"), nil, "535"},
		{"other envelope sender", password, "boss@kdg.be", []string{"a@example.com"}, msg(mailbox, "a@example.com"), nil, "550"},
		{"other From header", password, mailbox, []string{"a@example.com"}, msg("boss@kdg.be", "a@example.com"), nil, "554"},
		{"header recipient not in envelope", password, mailbox, []string{"a@example.com"}, msg(mailbox, "a@example.com, b@example.com"), nil, "554"},
		{"client IP not allowed", password, mailbox, []string{"a@example.com"}, msg(mailbox, "a@example.com"), func(c *config) {
			_, n, _ := net.ParseCIDR("192.168.0.0/24")
			c.AllowedNets = []*net.IPNet{n}
		}, "554"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			addr, fg := startRelay(t, tc.mutate)
			err := sendMail(addr, tc.pass, tc.from, tc.to, tc.body)
			if err == nil || !strings.Contains(err.Error(), tc.code) {
				t.Fatalf("want %s, got %v", tc.code, err)
			}
			if len(fg.messages) != 0 {
				t.Fatal("message reached Graph")
			}
		})
	}
}

func TestMailWithoutAuthRefused(t *testing.T) {
	addr, _ := startRelay(t, nil)
	c, err := smtp.Dial(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Mail(mailbox); err == nil || !strings.Contains(err.Error(), "530") {
		t.Fatalf("want 530, got %v", err)
	}
}

func TestGraphErrorsMapToSMTP(t *testing.T) {
	for status, code := range map[int]string{http.StatusServiceUnavailable: "451", http.StatusTooManyRequests: "451", http.StatusForbidden: "554"} {
		addr, fg := startRelay(t, nil)
		fg.status = status
		err := sendMail(addr, password, mailbox, []string{"a@example.com"}, msg(mailbox, "a@example.com"))
		if err == nil || !strings.Contains(err.Error(), code) {
			t.Fatalf("graph %d: want %s, got %v", status, code, err)
		}
	}
}

func TestRateLimit(t *testing.T) {
	addr, _ := startRelay(t, func(c *config) { c.RatePerMinute = 1 })
	if err := sendMail(addr, password, mailbox, []string{"a@example.com"}, msg(mailbox, "a@example.com")); err != nil {
		t.Fatal(err)
	}
	err := sendMail(addr, password, mailbox, []string{"a@example.com"}, msg(mailbox, "a@example.com"))
	if err == nil || !strings.Contains(err.Error(), "451") {
		t.Fatalf("want 451, got %v", err)
	}
}

func TestConfig(t *testing.T) {
	base := []string{"TENANT_ID=t", "CLIENT_ID=c", "CLIENT_SECRET=s", "MAILBOX=" + mailbox, "SMTP_USER_APP=" + password}
	if _, err := loadConfig(base); err != nil {
		t.Fatal(err)
	}
	if _, err := loadConfig(append(base, "CLIENT_SECRET=[[OCDI_MAIL_RELAY_CLIENT_SECRET]]")); !errors.Is(err, errPlaceholder) {
		t.Fatalf("placeholder: %v", err)
	}
	if _, err := loadConfig(append(base, "SMTP_USER_APP=short")); err == nil {
		t.Fatal("short password accepted")
	}
	if _, err := loadConfig(base[:4]); err == nil {
		t.Fatal("no users accepted")
	}
	c, err := loadConfig(append(base, "ALLOWED_NETS=192.168.0.118, 10.0.0.0/8"))
	if err != nil {
		t.Fatal(err)
	}
	if !c.allowed(net.ParseIP("192.168.0.118")) || c.allowed(net.ParseIP("192.168.0.119")) || !c.allowed(net.ParseIP("10.1.2.3")) {
		t.Fatal("ALLOWED_NETS wrong")
	}
}
