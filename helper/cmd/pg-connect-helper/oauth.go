package main

import (
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"pg-connect/helper/internal/config"
	"pg-connect/helper/internal/oauth"
)

// statsEvery is how often the OAuth counters are logged (when they changed).
const statsEvery = 5 * time.Minute

// startOAuth builds the verifier, binds the validator socket (0600) and starts
// serving and refreshing in the background. It does no blocking network I/O:
// the first discovery/JWKS fetch runs in the background, and the verifier works
// whether or not the tunnel is up (it uses the host network). stop closes
// the listener, removes the socket and logs the final counters.
func startOAuth(cfg *config.Config, log *slog.Logger) (stop func(time.Duration), err error) {
	roots, err := cfg.OAuthRootCAs()
	if err != nil {
		return nil, fmt.Errorf("oauth-ca-file: %w", err)
	}
	v, err := oauth.New(oauth.Config{
		Issuer: cfg.OAuthIssuer, Audience: cfg.OAuthAudience, IdentityClaim: cfg.OAuthIdentityClaim,
		RootCAs: roots, Log: log,
	})
	if err != nil {
		return nil, err
	}
	ln, err := oauth.Listen(cfg.OAuthSocket)
	if err != nil {
		return nil, fmt.Errorf("oauth-socket: %w", err)
	}
	srv := &oauth.Server{Verifier: v, Log: log}
	done := make(chan struct{})
	served := make(chan struct{})
	v.Start(done)
	go func() { defer close(served); _ = srv.Serve(ln) }()
	go func() {
		t := time.NewTicker(statsEvery)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				srv.LogSummary()
			case <-done:
				return
			}
		}
	}()
	log.Info("oauth: verifier listening", "socket", cfg.OAuthSocket, "issuer", cfg.OAuthIssuer, "identity_claim", cfg.OAuthIdentityClaim)
	return func(timeout time.Duration) {
		close(done)
		_ = ln.Close() // also unlinks the socket
		select {
		case <-served:
		case <-time.After(timeout):
		}
		srv.LogSummary()
	}, nil
}

// serveOAuth is `pg-connect-helper oauth-serve`: the verifier alone, without
// the tunnel (tests, and installations that only want Datum login).
func serveOAuth(args []string) int {
	term := make(chan os.Signal, 2)
	signal.Notify(term, syscall.SIGTERM, os.Interrupt)
	cfg, err := config.ParseOAuthOnly(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "pg-connect-helper: config:", err)
		return exitConfig
	}
	var lvl slog.Level
	_ = lvl.UnmarshalText([]byte(cfg.LogLevel))
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))
	stop, err := startOAuth(cfg, log)
	if err != nil {
		log.Error("oauth: start", "err", err)
		return exitSetup
	}
	<-term
	stop(3 * time.Second)
	return exitOK
}
