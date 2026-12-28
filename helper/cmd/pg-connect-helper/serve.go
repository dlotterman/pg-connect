package main

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"go.datum.net/connect-go"
	"go.datum.net/connect-go/credential"
	"go.datum.net/connect-go/masque"

	"pg-connect/helper/internal/admission"
	"pg-connect/helper/internal/config"
	"pg-connect/helper/internal/netstack"
	"pg-connect/helper/internal/policy"
	"pg-connect/helper/internal/sandbox"
	"pg-connect/helper/internal/splice"
	"pg-connect/helper/internal/status"
)

// Exit codes (docs/helper-contract.md section 4).
const (
	exitOK       = 0
	exitSetup    = 1
	exitConfig   = 2
	exitRevoked  = 3
	exitReplaced = 4
	exitStack    = 5
	exitClient   = 6
)

func serve(args []string, supervised bool) int {
	// SIGHUP would kill us by default. Take the signals before anything else.
	// Under the worker, changes arrive on the configuration channel instead.
	hup := make(chan os.Signal, 4)
	if supervised {
		signal.Ignore(syscall.SIGHUP)
	} else {
		signal.Notify(hup, syscall.SIGHUP)
	}
	// SIGINT under the worker means: another helper is about to take over.
	term := make(chan os.Signal, 4)
	signal.Notify(term, syscall.SIGTERM, os.Interrupt)

	var cfg *config.Config
	var cfgCh *config.Channel
	var err error
	if supervised {
		cfg, cfgCh, err = launchConfig(args)
	} else {
		cfg, err = config.Parse(args)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "pg-connect-helper: config:", err)
		return exitConfig
	}
	var lvl slog.Level
	_ = lvl.UnmarshalText([]byte(cfg.LogLevel))
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))
	slog.SetDefault(log)
	log.Info("pg-connect-helper starting", "version", version)
	fail := func(what string, err error) int {
		log.Error("config: "+what, "err", err)
		return exitConfig
	}
	// The ceilings come first: they hold even if the sandbox is off.
	confined, err := sandbox.Limit(cfg.MaxConnections)
	if err != nil {
		log.Warn("resource limits: not all set", "err", err)
	}

	var ch *status.Channel
	if supervised {
		if ch, err = status.Take(config.StatusFD); err != nil {
			return fail("status channel", err)
		}
	}

	// Files: every guard runs here, before S.
	pol, err := policy.Load(cfg.ReadPolicy, cfg.RequireTLS)
	if err != nil {
		return fail("policy", err)
	}
	roots, err := cfg.RootCAs()
	if err != nil {
		return fail("ca-file", err)
	}
	cred, err := credentialSource(cfg)
	if err != nil {
		return fail("credential", err)
	}
	mcfg := masque.Config{
		Authority:  cfg.Authority,
		Endpoint:   cfg.Endpoint,
		ServerName: cfg.ServerName,
		VPC:        cfg.VPC,
		RootCAs:    roots,
	}
	setHTTP(&mcfg, cfg.HTTP)
	client, err := connect.New(connect.Config{MASQUE: mcfg, Credential: cred, Logger: log})
	if err != nil {
		return fail("connect-go", err)
	}

	var stopOAuth func(time.Duration)
	if cfg.OAuthIssuer != "" {
		// The verifier does not depend on the tunnel; it starts before S so a
		// bad socket path is a setup failure, not a silent absence.
		stopOAuth, err = startOAuth(cfg, log)
		if err != nil {
			log.Error("oauth: start", "err", err)
			return exitSetup
		}
	}

	// Everything read only at start has been read. Confine the rest.
	if cfg.CAFile == "" || (cfg.OAuthIssuer != "" && cfg.OAuthCAFile == "") {
		_, _ = x509.SystemCertPool() // load the system roots now; they are cached
	}
	confined, err = sandbox.Apply(sandboxPlan(cfg), confined)
	if err != nil {
		log.Error("sandbox", "err", err)
		if stopOAuth != nil {
			stopOAuth(0)
		}
		return exitSetup
	}
	log.Info("sandbox", "on", confined.String(), "landlock_abi", confined.LandlockABI,
		"memory_limit_mb", sandbox.MemoryLimit(cfg.MaxConnections)>>20)

	ch.Started() // Configuration is valid. The tunnel has not started yet.

	rawDev, tnet, err := netstack.CreateNetTUN(nil, masque.InnerMTU)
	if err != nil {
		log.Error("netstack", "err", err)
		if stopOAuth != nil {
			stopOAuth(0)
		}
		return exitSetup
	}
	installTestHooks(tnet)
	devFailed := make(chan error, 2)
	dev := &watchedDevice{Device: rawDev, failed: devFailed}

	limiter := admission.New(limits(cfg))
	mgr := splice.New(splice.Options{
		Backend: cfg.Backend, Port: cfg.ListenPort,
		SetupTimeout: cfg.SetupTimeout, Keepalive: cfg.Keepalive,
		Policy: pol, Log: log,
		Limiter: limiter,
	})
	// Requests in flight are the dials (at most max-pending) plus the refusals
	// being answered; beyond this the forwarder drops SYNs and peers retransmit.
	// It can't be resized, so it fits the largest max-pending, which can change.
	tnet.SetSYNHandler(config.MaxPendingLimit*2+64, func(s *netstack.SYN) { mgr.HandleSYN(s) })

	var setupMS atomic.Uint64 // last tunnel setup latency
	stopPub := make(chan struct{})
	pubDone := make(chan struct{})
	sandboxWord := confined.Word()
	pub := status.NewPublisher(ch, func() status.Snapshot { return sample(client, mgr, &setupMS, sandboxWord) })
	go func() { defer close(pubDone); pub.Run(time.Second, stopPub) }()

	runCtx, cancelRun := context.WithCancel(context.Background())
	runErr := make(chan error, 1)
	go func() { runErr <- client.Run(runCtx, dev) }()

	loop := tunnelLoop{
		log: log, mgr: mgr, limiter: limiter, stack: tnet, status: ch, setupMS: &setupMS,
		term: term, hup: hup, cfg: cfg, quickInt: supervised, publish: pub.Publish,
		devFailed: devFailed, runErr: runErr, events: client.Events(),
	}
	if cfgCh != nil {
		loop.updates = cfgCh.Updates(func(err error) {
			log.Error("configuration not applied; keeping the old one", "err", err)
		})
	}
	code, runEnded := loop.run()

	deadline := loop.shutdown(code, runEnded, cancelRun)
	close(stopPub)
	<-pubDone
	pub.Publish() // a last snapshot, so the supervisor sees the final state
	if stopOAuth != nil {
		stopOAuth(time.Until(deadline))
	}
	log.Info("exit", "code", code)
	return code
}

// configWait bounds the wait for the first configuration. The worker queues it
// before it starts the helper, so only a broken launch waits at all.
const configWait = 5 * time.Second

// launchConfig checks the supervised command line and takes the first
// configuration from fd 4.
func launchConfig(args []string) (*config.Config, *config.Channel, error) {
	if err := config.CheckLaunch(args); err != nil {
		return nil, nil, err
	}
	ch, err := config.TakeChannel(config.ConfigFD)
	if err != nil {
		return nil, nil, err
	}
	cfg, err := ch.Receive(configWait)
	return cfg, ch, err
}

// sandboxPlan lists what the running helper still needs: the resolver's files,
// the files of a setup in files that it reads again, and its TCP ports.
func sandboxPlan(c *config.Config) sandbox.Plan {
	p := sandbox.Plan{
		Off:       !c.Sandbox,
		ReadFiles: []string{"/etc/resolv.conf", "/etc/hosts", "/etc/nsswitch.conf"},
		// The OAuth verifier fetches the issuer's keys, through a proxy if one is set.
		AnyTCP:     c.OAuthIssuer != "",
		TCPConnect: []uint16{c.Backend.Port(), 53, authorityPort(c.Authority)},
	}
	if c.Endpoint != "" {
		p.TCPConnect = append(p.TCPConnect, authorityPort(c.Endpoint))
	}
	for _, f := range []string{c.Policy, c.GrantFile} {
		if f != "" {
			p.ReadDirs = append(p.ReadDirs, f)
		}
	}
	return p
}

// authorityPort is the port of host[:port], 443 if none. config checked the form.
func authorityPort(hostport string) uint16 {
	if _, port, err := net.SplitHostPort(hostport); err == nil {
		if n, err := strconv.Atoi(port); err == nil {
			return uint16(n)
		}
	}
	return 443
}

func limits(c *config.Config) admission.Limits {
	return admission.Limits{Pending: c.MaxPending, Global: c.MaxConnections, PerRule: c.MaxPerPeer}
}

// credentialSource builds the per-attempt credential and checks, once, that
// it can be produced now (so that a bad key or grant file is exit 2, not a
// reconnect loop).
func credentialSource(cfg *config.Config) (connect.CredentialSource, error) {
	if cfg.GrantFile != "" {
		path := cfg.GrantFile
		// The file is re-read on every attempt (a rotated grant is picked up),
		// under the file rules each time; masque.GrantFile does the parsing.
		src := credential.Func(func(ctx context.Context) (connect.Credential, error) {
			if _, err := config.ReadFile(path, true); err != nil {
				return nil, err
			}
			return masque.GrantFile(path).Credential(ctx)
		})
		if _, err := config.ReadFile(path, true); err != nil {
			return nil, err
		}
		g, err := masque.GrantFile(path).Grant()
		if err != nil {
			return nil, fmt.Errorf("grant file: %w", err)
		}
		if g.VPC != "" && g.VPC != cfg.VPC {
			return nil, fmt.Errorf("grant file is for vpc %q, not %q", g.VPC, cfg.VPC)
		}
		return src, nil
	}
	key, err := cfg.SigningKey()
	if err != nil {
		return nil, err
	}
	// connect-go's Connector key signs a dck1 token for the gateway host on
	// every attempt. As a connect.KeySource it also follows the SDK
	// contract's refusals: a 401 before the tunnel is up means the key isn't
	// known yet and is retried for 30 s; a 403, or a 401 after that, ends
	// the run with ErrRevoked (exit 3).
	return credential.NewConnectorKey(credential.ConnectorKeyConfig{
		Seed:  key.Seed(),
		KeyID: hex.EncodeToString(key.Public().(ed25519.PublicKey)),
		VPC:   cfg.VPC,
	})
}

// sample builds one status snapshot (everything but sequence and clock).
func sample(c *connect.Client, m *splice.Manager, setupMS *atomic.Uint64, sandboxWord uint64) status.Snapshot {
	state := c.State()
	tunnel := c.Stats()
	sessions := m.Stats()
	use := sandbox.ReadUsage()
	s := status.Snapshot{
		Reconnects:        tunnel.Reconnects,
		TunnelPktsIn:      tunnel.PacketsIn,
		TunnelPktsOut:     tunnel.PacketsOut,
		TunnelBytesIn:     tunnel.BytesIn,
		TunnelBytesOut:    tunnel.BytesOut,
		TunnelPktsDropped: tunnel.Dropped,

		SessionsOpen:        sessions.Open,
		SessionsAccepted:    sessions.Accepted,
		RefusedNoPolicy:     sessions.RefusedPolicy,
		RefusedGlobal:       sessions.RefusedGlobal,
		RefusedPerPeer:      sessions.RefusedPerPeer,
		RefusedPending:      sessions.RefusedPending,
		BackendDialFailures: sessions.DialFailures,
		BytesToBackend:      sessions.BytesToBackend,
		BytesToPeer:         sessions.BytesToPeer,
		ClosedByReload:      sessions.ClosedByReload,
		ClosedByAddrChange:  sessions.ClosedByAddrChange,
		PolicyGeneration:    sessions.PolicyGeneration,
		PolicyRules:         sessions.PolicyRules,
		SetupLatencyMS:      setupMS.Load(),

		MemoryBytes:      use.MemoryBytes,
		MemoryLimitBytes: use.MemoryLimitBytes,
		OpenFiles:        use.OpenFiles,
		OpenFilesLimit:   use.OpenFilesLimit,
		Goroutines:       use.Goroutines,
		Threads:          use.Threads,
		Sandbox:          sandboxWord,
	}
	switch state {
	case connect.StateConnecting:
		s.State = status.StateConnecting
	case connect.StateUp:
		s.State = status.StateUp
	case connect.StateFallback:
		s.State = status.StateFallback
	case connect.StateRevoked:
		s.State = status.StateRevoked
	default: // down, replaced (no wire state of its own; the helper exits)
		s.State = status.StateDown
	}
	if s.State == status.StateUp || s.State == status.StateFallback {
		if tunnel.Path.Transport == "h3" {
			s.Transport = status.TransportH3
		} else {
			s.Transport = status.TransportH2
		}
	}
	if sessions.Bound {
		s.Bound = 1
		s.SetAddr(sessions.Addr)
	}
	return s
}
