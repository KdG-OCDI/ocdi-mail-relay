package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// sendError is a failed send. Temporary errors get an SMTP 4xx answer, so the client may try again.
type sendError struct {
	Temporary bool
	Status    int
	Msg       string
}

func (e *sendError) Error() string { return fmt.Sprintf("graph: HTTP %d: %s", e.Status, e.Msg) }

// graphClient sends MIME messages as one mailbox through Microsoft Graph, with an app-only token
// (client credentials). The token is cached until shortly before it expires.
type graphClient struct {
	cfg  *config
	http *http.Client

	mu     sync.Mutex
	token  string
	expiry time.Time
}

func newGraphClient(cfg *config) *graphClient {
	return &graphClient{cfg: cfg, http: &http.Client{Timeout: 30 * time.Second}}
}

func (g *graphClient) accessToken(ctx context.Context) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.token != "" && time.Now().Before(g.expiry) {
		return g.token, nil
	}
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {g.cfg.ClientID},
		"client_secret": {g.cfg.ClientSecret},
		"scope":         {"https://graph.microsoft.com/.default"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.cfg.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := g.http.Do(req)
	if err != nil {
		return "", &sendError{Temporary: true, Msg: "token request: " + err.Error()}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return "", &sendError{Temporary: resp.StatusCode >= 500, Status: resp.StatusCode, Msg: "token request: " + errorText(body)}
	}
	var t struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &t); err != nil || t.AccessToken == "" {
		return "", &sendError{Temporary: true, Status: resp.StatusCode, Msg: "token response without access_token"}
	}
	g.token = t.AccessToken
	g.expiry = time.Now().Add(time.Duration(t.ExpiresIn)*time.Second - 5*time.Minute)
	return g.token, nil
}

func (g *graphClient) dropToken() {
	g.mu.Lock()
	g.token = ""
	g.mu.Unlock()
}

// send posts the raw MIME message to /users/{mailbox}/sendMail. Graph answers 202 when it accepts it.
func (g *graphClient) send(ctx context.Context, mime []byte) error {
	body := base64.StdEncoding.EncodeToString(mime)
	endpoint := g.cfg.GraphURL + "/users/" + url.PathEscape(g.cfg.Mailbox) + "/sendMail"
	for attempt := 0; attempt < 2; attempt++ {
		token, err := g.accessToken(ctx)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "text/plain")
		resp, err := g.http.Do(req)
		if err != nil {
			return &sendError{Temporary: true, Msg: err.Error()}
		}
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusAccepted:
			return nil
		case resp.StatusCode == http.StatusUnauthorized && attempt == 0:
			g.dropToken() // expired or revoked: fetch a new token once
			continue
		default:
			temp := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
			return &sendError{Temporary: temp, Status: resp.StatusCode, Msg: errorText(respBody)}
		}
	}
	return &sendError{Temporary: true, Status: http.StatusUnauthorized, Msg: "unauthorized after new token"}
}

// errorText pulls a short message out of an Entra or Graph JSON error.
func errorText(body []byte) string {
	var e struct {
		Error            json.RawMessage `json:"error"`
		ErrorDescription string          `json:"error_description"`
	}
	if json.Unmarshal(body, &e) == nil {
		if e.ErrorDescription != "" {
			return firstLine(e.ErrorDescription)
		}
		var ge struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if json.Unmarshal(e.Error, &ge) == nil && ge.Code != "" {
			return ge.Code + ": " + firstLine(ge.Message)
		}
	}
	return firstLine(string(bytes.TrimSpace(body)))
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
