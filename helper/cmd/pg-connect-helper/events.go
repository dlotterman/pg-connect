package main

import (
	"errors"
	"log/slog"
	"net/netip"
	"os"
	"sync/atomic"
	"time"

	"go.datum.net/connect-go"

	"pg-connect/helper/internal/netstack"
	"pg-connect/helper/internal/splice"
	"pg-connect/helper/internal/status"
)

// flushGrace is how long the tunnel is kept up after sessions were reset on
// purpose, so that the RSTs are on the wire before the client stops.
const flushGrace = 300 * time.Millisecond

type tunnelLoop struct {
	log          *slog.Logger
	mgr          *splice.Manager
	stack        *netstack.Net
	status       *status.Channel
	setupMS      *atomic.Uint64
	drainTimeout time.Duration

	term, hup <-chan os.Signal
	devFailed <-chan error
	runErr    <-chan error
	events    <-chan connect.Event
}

// run reports whether it consumed the single result of client.Run. Shutdown
// needs that detail to decide when to close the device and whether to wait.
func (l *tunnelLoop) run() (code int, runEnded bool) {
	var ready bool
	var connecting time.Time
	for {
		select {
		case <-l.term:
			l.log.Info("SIGTERM: draining", "timeout", l.drainTimeout)
			forced := l.mgr.Drain(l.drainTimeout)
			l.log.Info("drained", "closed_at_deadline", forced)
			if forced > 0 {
				time.Sleep(flushGrace)
			}
			return exitOK, false
		case <-l.hup:
			if err := l.mgr.Reload(); err != nil {
				l.log.Error("policy reload failed; keeping the old table", "err", err)
			} else {
				st := l.mgr.Stats()
				l.log.Info("policy reloaded", "generation", st.PolicyGeneration, "rules", st.PolicyRules)
			}
		case err := <-l.devFailed:
			l.log.Error("the helper's own netstack failed", "err", err)
			return exitStack, false
		case <-l.stack.Done():
			l.log.Error("the helper's own netstack was closed")
			return exitStack, false
		case err := <-l.runErr:
			return clientExitCode(l.log, err), true
		case ev := <-l.events:
			l.log.Info("event", "state", ev.State, "transport", ev.Path.Transport, "err", ev.Err)
			switch ev.State {
			case connect.StateConnecting:
				connecting = time.Now()
			case connect.StateUp, connect.StateFallback:
				if !connecting.IsZero() {
					l.setupMS.Store(max(1, uint64(time.Since(connecting).Milliseconds())))
					connecting = time.Time{}
				}
				if code := apply(l.log, l.mgr, l.stack, ev.Network); code != exitOK {
					return code, false
				}
				if !ready {
					ready = true
					l.status.Ready()
				}
			}
		}
	}
}

func clientExitCode(log *slog.Logger, err error) int {
	switch {
	case errors.Is(err, connect.ErrRevoked):
		log.Error("credential refused and stays refused", "err", err)
		return exitRevoked
	case errors.Is(err, connect.ErrReplaced):
		log.Error("session replaced by another client", "err", err)
		return exitReplaced
	default:
		log.Error("the SDK client ended unexpectedly", "err", err)
		return exitClient
	}
}

// apply installs the assigned address. The same address is a no-op (late
// route updates, a reconnect), so live sessions survive.
func apply(log *slog.Logger, mgr *splice.Manager, tnet *netstack.Net, nw connect.Network) int {
	a := nw.Address
	if !a.Is6() || a.Is4In6() {
		log.Error("the provider assigned a non-IPv6 address; only IPv6 is supported", "addr", a)
		return exitSetup
	}
	changed, err := mgr.SetAddress(a, func(a netip.Addr) error { return tnet.SetAddresses([]netip.Addr{a}) })
	if err != nil {
		log.Error("apply address", "addr", a, "err", err)
		if errors.Is(err, os.ErrClosed) {
			return exitStack
		}
		return exitSetup
	}
	if changed {
		log.Info("READY listening", "addr", netip.AddrPortFrom(a, 0), "prefix", nw.Prefix, "mtu", nw.MTU, "routes", nw.Routes)
	}
	return exitOK
}
