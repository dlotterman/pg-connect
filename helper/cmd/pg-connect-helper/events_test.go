package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync/atomic"
	"syscall"
	"testing"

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
