package main

import (
	"errors"
	"log/slog"
	"net/netip"
	"os"
	"sync/atomic"
	"time"

	"go.datum.net/connect-go"

	"pg-connect/helper/internal/admission"
	"pg-connect/helper/internal/config"
	"pg-connect/helper/internal/netstack"
	"pg-connect/helper/internal/sandbox"
	"pg-connect/helper/internal/splice"
	"pg-connect/helper/internal/status"
)

type tunnelLoop struct {
	log     *slog.Logger
	mgr     *splice.Manager
	stack   *netstack.Net
	status  *status.Channel
	limiter *admission.Limiter
	setupMS *atomic.Uint64
	cfg     *config.Config // the configuration in use
	publish func()         // sends a status packet now; may be nil in tests

	quickInt bool // SIGINT limits the drain to replaceDrain
	quick    bool

	term, hup <-chan os.Signal
	updates   <-chan *config.Config // from the worker; nil in `run`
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
		case sig := <-l.term:
			l.quick = l.quickInt && sig == os.Interrupt
			return exitOK, false
		case <-l.hup:
			l.reconfigure(l.cfg)
		case cfg, ok := <-l.updates:
			if !ok {
				l.log.Error("the configuration channel was closed; stopping")
				return exitOK, false
			}
			l.reconfigure(cfg)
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
			}
			// Report the change now. Before R, so that whoever sees the helper
			// ready also sees its address.
			if l.publish != nil {
				l.publish()
			}
			if !ready && (ev.State == connect.StateUp || ev.State == connect.StateFallback) {
				ready = true
				l.status.Ready()
			}
		}
	}
}

// reconfigure applies a new configuration to the running tunnel, all of it or
// none of it. The peer rules and the TLS check are published as one table, so no
// peer is admitted under a mix of old and new; limits and timers follow. The
// worker restarts the helper for changes to anything else.
func (l *tunnelLoop) reconfigure(cfg *config.Config) {
	if !l.cfg.SameTunnel(*cfg) {
		l.log.Error("configuration not applied: it changes settings that need a new helper")
		return
	}
	if err := l.mgr.Reload(cfg.ReadPolicy, cfg.RequireTLS); err != nil {
		l.log.Error("policy reload failed; keeping the old table and limits", "err", err)
		return
	}
	l.limiter.SetLimits(limits(cfg))
	sandbox.SetMemory(cfg.MaxConnections)
	l.mgr.SetTimeouts(cfg.SetupTimeout, cfg.Keepalive)
	l.cfg = cfg
	st := l.mgr.Stats()
	l.log.Info("policy reloaded", "generation", st.PolicyGeneration, "rules", st.PolicyRules,
		"max_connections", cfg.MaxConnections, "max_pending", cfg.MaxPending, "max_connections_per_peer", cfg.MaxPerPeer,
		"require_tls", cfg.RequireTLS)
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
