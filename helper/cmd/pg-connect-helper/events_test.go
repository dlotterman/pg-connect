package main

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.datum.net/connect-go"
	"go.datum.net/connect-go/masque"

	"pg-connect/helper/internal/netstack"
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
		runErr: results, drainTimeout: 50 * time.Millisecond,
	}
	go func() {
		<-stack.Done()
		results <- net.ErrClosed
	}()
	start := time.Now()
	loop.shutdown(exitOK, false, func() {})
	if elapsed := time.Since(start); elapsed >= loop.drainTimeout+2*time.Second {
		t.Fatalf("exceeded supervisor deadline after %s", elapsed)
	}
	select {
	case <-stack.Done():
	default:
		t.Fatal("device still open")
	}
}
