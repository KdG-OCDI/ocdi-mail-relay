// ocdi-mail-relay accepts mail over SMTP from trusted apps and sends it through Microsoft Graph
// (sendMail) as one fixed mailbox. See README.md.
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/emersion/go-smtp"
)

var version = "dev"

func main() {
	healthcheck := flag.Bool("healthcheck", false, "check that the SMTP port answers, then exit (for Docker HEALTHCHECK)")
	flag.Parse()

	if *healthcheck {
		os.Exit(checkHealth(envOr("LISTEN", ":2525")))
	}

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cfg, err := loadConfig(os.Environ())
	if errors.Is(err, errPlaceholder) {
		// Komodo leaves an unknown [[VARIABLE]] as literal text: wait instead of restarting in a loop.
		log.Error("waiting: set the Komodo secret variables, then redeploy", "error", err.Error())
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		<-sig
		return
	}
	if err != nil {
		log.Error("bad configuration", "error", err.Error())
		os.Exit(2)
	}

	s := smtp.NewServer(&backend{cfg: cfg, graph: newGraphClient(cfg), log: log, rate: newRateLimiter(cfg.RatePerMinute)})
	s.Addr = cfg.Listen
	s.Domain = cfg.Hostname
	s.MaxMessageBytes = cfg.MaxBytes
	s.MaxRecipients = cfg.MaxRcpts
	s.ReadTimeout = 60 * time.Second
	s.WriteTimeout = 60 * time.Second
	// Plain-text AUTH on purpose: the relay only listens on the private network and checks the client IP.
	s.AllowInsecureAuth = true

	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		<-sig
		log.Info("stopping")
		_ = s.Close()
	}()

	log.Info("listening", "addr", cfg.Listen, "mailbox", cfg.Mailbox, "users", len(cfg.Users), "allowed_nets", len(cfg.AllowedNets), "version", version)
	if err := s.ListenAndServe(); err != nil && !errors.Is(err, smtp.ErrServerClosed) {
		log.Error("server stopped", "error", err.Error())
		os.Exit(1)
	}
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// checkHealth connects to the local SMTP port and expects the 220 greeting.
func checkHealth(listen string) int {
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", port), 3*time.Second)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "220") {
		fmt.Fprintln(os.Stderr, "no 220 greeting:", strings.TrimSpace(line), err)
		return 1
	}
	_, _ = c.Write([]byte("QUIT\r\n"))
	return 0
}
