package main

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.datum.net/connect-go"
	"go.datum.net/connect-go/masque"

	"pg-connect/helper/internal/admission"
	"pg-connect/helper/internal/config"
	"pg-connect/helper/internal/netstack"
	"pg-connect/helper/internal/policy"
	"pg-connect/helper/internal/splice"
)

// Shutdown must wait for client.Run exactly once, even on early failures.
func TestTunnelLoopExit(t *testing.T) {
	dev, stack, err := netstack.CreateNetTUN(nil, masque.InnerMTU)
	if err != nil {
		t.Fatal(err)
	}
	defer dev.Close()
	mgr := splice.New(splice.Options{})
	defer mgr.Close()
	loop := tunnelLoop{log: slog.New(slog.DiscardHandler), stack: stack, mgr: mgr, setupMS: new(atomic.Uint64)}
	check := func(t *testing.T, want int, consumed bool) {
		t.Helper()
		if code, ended := loop.run(); code != want || ended != consumed {
			t.Fatalf("run() = (%d, %t), want (%d, %t)", code, ended, want, consumed)
		}
	}

	results := make(chan error, 1)
	loop.runErr = results
	for _, tc := range []struct {
		err  error
		want int
	}{
		{fmt.Errorf("client: %w", connect.ErrRevoked), exitRevoked},
		{fmt.Errorf("client: %w", connect.ErrReplaced), exitReplaced},
		{errors.New("unexpected failure"), exitClient},
		{nil, exitClient},
	} {
		results <- tc.err
		check(t, tc.want, true)
	}

	failed := make(chan error, 1)
	loop.devFailed = failed
	failed <- os.ErrClosed
	check(t, exitStack, false)

	events := make(chan connect.Event, 2)
	loop.events = events
	events <- connect.Event{State: connect.StateConnecting}
	events <- connect.Event{State: connect.StateUp} // missing assigned IPv6 address
	check(t, exitSetup, false)

	term := make(chan os.Signal, 1)
	loop.term = term
	term <- syscall.SIGTERM
	check(t, exitOK, false)
}

func TestShutdownDoesNotWaitTwiceForClient(t *testing.T) {
	_, stack, err := netstack.CreateNetTUN(nil, masque.InnerMTU)
	if err != nil {
		t.Fatal(err)
	}
	defer stack.Close()
	mgr := splice.New(splice.Options{})
	loop := tunnelLoop{
		log: slog.New(slog.DiscardHandler), stack: stack, mgr: mgr,
		runErr: make(chan error), // result already consumed in run
	}
	cancelled := false
	start := time.Now()
	loop.shutdown(exitClient, true, func() { cancelled = true })
	if !cancelled || time.Since(start) >= time.Second {
		t.Fatal("shutdown waited for an already consumed client result")
	}
	select {
	case <-stack.Done():
	default:
		t.Fatal("device still open")
	}
}

func TestShutdownInterruptsClientWaitingOnDevice(t *testing.T) {
	_, stack, err := netstack.CreateNetTUN(nil, masque.InnerMTU)
	if err != nil {
		t.Fatal(err)
	}
	defer stack.Close()
	mgr := splice.New(splice.Options{})
	results := make(chan error, 1)
	loop := tunnelLoop{
		log: slog.New(slog.DiscardHandler), stack: stack, mgr: mgr,
		runErr: results, cfg: &config.Config{DrainTimeout: 50 * time.Millisecond},
	}
	go func() {
		<-stack.Done()
		results <- net.ErrClosed
	}()
	start := time.Now()
	loop.shutdown(exitOK, false, func() {})
	if elapsed := time.Since(start); elapsed >= loop.cfg.DrainTimeout+2*time.Second {
		t.Fatalf("exceeded supervisor deadline after %s", elapsed)
	}
	select {
	case <-stack.Done():
	default:
		t.Fatal("device still open")
	}
}

// A configuration is applied whole, or not at all.
func TestReconfigure(t *testing.T) {
	file := filepath.Join(t.TempDir(), "policy")
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("fd20::/64 127.0.1.1\n")
	cfg, err := config.Parse([]string{"--authority", "a", "--vpc", "n/v", "--key-file", "/k", "--policy", file})
	if err != nil {
		t.Fatal(err)
	}
	pol, err := policy.Load(cfg.ReadPolicy, cfg.RequireTLS)
	if err != nil {
		t.Fatal(err)
	}
	lim := admission.New(limits(cfg))
	mgr := splice.New(splice.Options{Policy: pol, Limiter: lim})
	defer mgr.Close()
	loop := tunnelLoop{log: slog.New(slog.DiscardHandler), mgr: mgr, limiter: lim, cfg: cfg}
	rule := netip.MustParsePrefix("fd20::/64")
	admits := func() int {
		n := 0
		var held []*admission.Permit
		for ; n < 2000; n++ {
			p, why := lim.Acquire(rule)
			if why != admission.Granted {
				break
			}
			p.DialDone()
			held = append(held, p)
		}
		for _, p := range held {
			p.Release()
		}
		return n
	}

	next := *cfg
	next.MaxPerPeer, next.DrainTimeout = 3, time.Second
	write("fd20::/64 127.0.1.1\nfd21::/64 127.0.1.2\n")
	loop.reconfigure(&next)
	if st := mgr.Stats(); st.PolicyGeneration != 2 || st.PolicyRules != 2 || admits() != 3 || loop.cfg != &next {
		t.Fatalf("not applied: %+v, admits %d", st, admits())
	}

	bad := next
	bad.MaxPerPeer = 1
	write("nonsense\n")
	loop.reconfigure(&bad)
	if st := mgr.Stats(); st.PolicyGeneration != 2 || admits() != 3 || loop.cfg != &next {
		t.Fatalf("a bad policy changed something: %+v, admits %d", st, admits())
	}

	write("fd20::/64 127.0.1.1\n")
	other := next
	other.VPC, other.MaxPerPeer = "n/other", 1
	loop.reconfigure(&other)
	if st := mgr.Stats(); st.PolicyGeneration != 2 || admits() != 3 {
		t.Fatalf("a configuration for another tunnel was applied: %+v", st)
	}
}

// The worker closing its end means there is no supervisor left to obey.
func TestClosedConfigChannelStops(t *testing.T) {
	_, stack, err := netstack.CreateNetTUN(nil, masque.InnerMTU)
	if err != nil {
		t.Fatal(err)
	}
	defer stack.Close()
	mgr := splice.New(splice.Options{})
	defer mgr.Close()
	updates := make(chan *config.Config)
	close(updates)
	loop := tunnelLoop{log: slog.New(slog.DiscardHandler), stack: stack, mgr: mgr, updates: updates}
	if code, ended := loop.run(); code != exitOK || ended {
		t.Fatalf("run() = (%d, %t)", code, ended)
	}
}

// SIGINT from the worker is a planned restart: the drain is short.
func TestQuickDrain(t *testing.T) {
	_, stack, err := netstack.CreateNetTUN(nil, masque.InnerMTU)
	if err != nil {
		t.Fatal(err)
	}
	defer stack.Close()
	for _, tc := range []struct {
		sig        os.Signal
		supervised bool
		configured time.Duration
		want       time.Duration
	}{
		{os.Interrupt, true, time.Minute, replaceDrain},
		{os.Interrupt, true, time.Millisecond, time.Millisecond},
		{os.Interrupt, false, time.Minute, time.Minute},
		{syscall.SIGTERM, true, time.Minute, time.Minute},
	} {
		term := make(chan os.Signal, 1)
		term <- tc.sig
		loop := tunnelLoop{log: slog.New(slog.DiscardHandler), stack: stack, term: term,
			quickInt: tc.supervised, cfg: &config.Config{DrainTimeout: tc.configured}}
		if code, _ := loop.run(); code != exitOK || loop.drainTimeout() != tc.want {
			t.Errorf("%v supervised=%t: exit %d, drain %s, want %s", tc.sig, tc.supervised, code, loop.drainTimeout(), tc.want)
		}
	}
}

// Every tunnel event is reported at once.
func TestEventsArePublished(t *testing.T) {
	_, stack, err := netstack.CreateNetTUN(nil, masque.InnerMTU)
	if err != nil {
		t.Fatal(err)
	}
	defer stack.Close()
	events := make(chan connect.Event)
	term := make(chan os.Signal, 1)
	n := 0
	loop := tunnelLoop{log: slog.New(slog.DiscardHandler), stack: stack, setupMS: new(atomic.Uint64),
		events: events, term: term, publish: func() { n++ }}
	go func() {
		events <- connect.Event{State: connect.StateConnecting}
		events <- connect.Event{State: connect.StateDown}
		term <- syscall.SIGTERM
	}()
	if loop.run(); n != 2 {
		t.Fatalf("published %d times", n)
	}
}
