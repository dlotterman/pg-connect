//go:build testhooks

package main

import (
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"pg-connect/helper/internal/netstack"
)

// Test-only build (-tags testhooks): SIGUSR1 closes the helper's own
// netstack, to show that the helper notices and exits 5. Never part of the
// production binary.
func installTestHooks(n *netstack.Net) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGUSR1)
	go func() {
		<-ch
		slog.Warn("TESTHOOK: closing own netstack")
		_ = n.Close()
	}()
}
