package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
)

// errPlaceholder means a secret still holds an unfilled Komodo variable such as "[[NAME]]".
var errPlaceholder = errors.New("a secret is not set yet (still a [[VARIABLE]] placeholder)")

type config struct {
	Listen        string            // SMTP listen address, e.g. ":2525"
	Hostname      string            // name in the SMTP greeting
	TenantID      string            // Entra tenant ID
	ClientID      string            // Entra app (client) ID
	ClientSecret  string            // Entra client secret
	Mailbox       string            // the one mailbox all mail is sent from
	Users         map[string]string // SMTP username -> password
	AllowedNets   []*net.IPNet      // client networks allowed to connect; empty = any
	MaxBytes      int64             // largest message accepted
	MaxRcpts      int               // most recipients per message
	RatePerMinute int               // messages per user per minute
	TokenURL      string            // override for tests
	GraphURL      string            // override for tests
}

// loadConfig reads the configuration from environment variables (see README.md).
func loadConfig(environ []string) (*config, error) {
	env := map[string]string{}
	for _, kv := range environ {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	get := func(k, def string) string {
		if v := strings.TrimSpace(env[k]); v != "" {
			return v
		}
		return def
	}

	c := &config{
		Listen:   get("LISTEN", ":2525"),
		Hostname: get("HOSTNAME_SMTP", "ocdi-mail-relay"),
		TenantID: get("TENANT_ID", ""),
		ClientID: get("CLIENT_ID", ""),
		Mailbox:  strings.ToLower(get("MAILBOX", "")),
		Users:    map[string]string{},
	}

	c.ClientSecret = get("CLIENT_SECRET", "")
	if f := get("CLIENT_SECRET_FILE", ""); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("CLIENT_SECRET_FILE: %w", err)
		}
		c.ClientSecret = strings.TrimSpace(string(b))
	}

	// One SMTP account per client app: SMTP_USER_<NAME>=<password>, username = lowercase <NAME>.
	for k, v := range env {
		if name, ok := strings.CutPrefix(k, "SMTP_USER_"); ok && name != "" {
			c.Users[strings.ToLower(name)] = v
		}
	}

	var err error
	if c.MaxBytes, err = intEnv(get("MAX_MESSAGE_BYTES", "3000000"), 1); err != nil {
		return nil, fmt.Errorf("MAX_MESSAGE_BYTES: %w", err)
	}
	maxRcpts, err := intEnv(get("MAX_RECIPIENTS", "50"), 1)
	if err != nil {
		return nil, fmt.Errorf("MAX_RECIPIENTS: %w", err)
	}
	c.MaxRcpts = int(maxRcpts)
	rate, err := intEnv(get("RATE_PER_MINUTE", "60"), 1)
	if err != nil {
		return nil, fmt.Errorf("RATE_PER_MINUTE: %w", err)
	}
	c.RatePerMinute = int(rate)

	for _, s := range strings.Split(get("ALLOWED_NETS", ""), ",") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if !strings.Contains(s, "/") {
			if strings.Contains(s, ":") {
				s += "/128"
			} else {
				s += "/32"
			}
		}
		_, n, err := net.ParseCIDR(s)
		if err != nil {
			return nil, fmt.Errorf("ALLOWED_NETS: %w", err)
		}
		c.AllowedNets = append(c.AllowedNets, n)
	}

	c.TokenURL = get("TOKEN_URL", "https://login.microsoftonline.com/"+c.TenantID+"/oauth2/v2.0/token")
	c.GraphURL = strings.TrimRight(get("GRAPH_URL", "https://graph.microsoft.com/v1.0"), "/")

	// Placeholders first: a missing Komodo variable must say so, not "missing CLIENT_SECRET".
	secrets := []string{c.ClientSecret}
	for _, p := range c.Users {
		secrets = append(secrets, p)
	}
	for _, s := range secrets {
		if strings.HasPrefix(s, "[[") {
			return nil, errPlaceholder
		}
	}

	var missing []string
	for k, v := range map[string]string{"TENANT_ID": c.TenantID, "CLIENT_ID": c.ClientID, "CLIENT_SECRET": c.ClientSecret, "MAILBOX": c.Mailbox} {
		if v == "" {
			missing = append(missing, k)
		}
	}
	if len(c.Users) == 0 {
		missing = append(missing, "SMTP_USER_<NAME>")
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("missing settings: %s", strings.Join(missing, ", "))
	}
	for u, p := range c.Users {
		if len(p) < 16 {
			return nil, fmt.Errorf("password of SMTP user %q is shorter than 16 characters", u)
		}
	}
	return c, nil
}

func intEnv(s string, min int64) (int64, error) {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, err
	}
	if n < min {
		return 0, fmt.Errorf("must be at least %d", min)
	}
	return n, nil
}

func (c *config) allowed(ip net.IP) bool {
	if len(c.AllowedNets) == 0 {
		return true
	}
	for _, n := range c.AllowedNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}
