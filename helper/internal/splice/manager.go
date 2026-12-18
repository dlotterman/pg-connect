// Package splice connects admitted peers to PostgreSQL from the loopback
// source selected by their policy rule.
//
// HandleSYN checks the destination, policy and limits before dialing the
// backend. It completes the peer handshake only after the dial succeeds and
// a second check confirms the address and policy still allow the session.
package splice

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"pg-connect/helper/internal/admission"
	"pg-connect/helper/internal/netstack"
	"pg-connect/helper/internal/policy"
)

// SYN is what the manager needs from a connection request.
// *netstack.SYN implements it.
type SYN interface {
	Local() netip.AddrPort
	Remote() netip.AddrPort
	Reject()
	Accept(ka netstack.Keepalive, handshake time.Duration) (net.Conn, error)
}

type Options struct {
	Backend      netip.AddrPort
	Port         uint16        // the service port on the gVPC address
	SetupTimeout time.Duration // initial value, see SetTimeouts
	Keepalive    time.Duration // initial value, see SetTimeouts
	Policy       *policy.Live  // the rules and the TLS check, see Reload
	Limiter      *admission.Limiter
	Log          *slog.Logger
}

type Manager struct {
	o      Options
	ctx    context.Context // canceled by Close: ends dials in progress
	cancel context.CancelFunc
	bo     Backoff

	setupTimeout, keepaliveEvery atomic.Int64 // time.Duration

	// dial is replaceable by in-package tests.
	dial func(ctx context.Context, src netip.Addr, backend netip.AddrPort) (net.Conn, error)

	mu       sync.Mutex
	addr     netip.Addr
	addrSet  bool
	draining bool
	sessions map[*session]struct{}
	active   int           // HandleSYN calls past admission (dialing or relaying)
	idle     chan struct{} // closed when draining and active == 0
	idleDone bool

	accepted, refusedPolicy, dialFail atomic.Uint64
	bytesToBackend, bytesToPeer       atomic.Uint64
	closedReload, closedAddr          atomic.Uint64
	handshakeTimeouts                 atomic.Uint64
	refusedNoTLS                      atomic.Uint64

	logRefused, logDial, logNoTLS throttle
}

func New(o Options) *Manager {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	m := &Manager{o: o, sessions: map[*session]struct{}{}, idle: make(chan struct{})}
	m.ctx, m.cancel = context.WithCancel(context.Background())
	m.dial = m.dialBackend
	m.SetTimeouts(o.SetupTimeout, o.Keepalive)
	return m
}

// SetTimeouts changes the dial deadline and the keepalive interval for
// sessions that start from now on.
func (m *Manager) SetTimeouts(setup, keepalive time.Duration) {
	m.setupTimeout.Store(int64(setup))
	m.keepaliveEvery.Store(int64(keepalive))
}

// Stats is a point-in-time copy of the counters.
type Stats struct {
	Bound                              bool
	Addr                               netip.Addr
	Open, Accepted                     uint64
	RefusedPolicy, RefusedGlobal       uint64
	RefusedPerPeer, RefusedPending     uint64
	DialFailures                       uint64
	BytesToBackend, BytesToPeer        uint64
	ClosedByReload, ClosedByAddrChange uint64
	PolicyGeneration, PolicyRules      uint64
	HandshakeTimeouts                  uint64 // not in the status packet; for logs and tests
	RefusedNoTLS                       uint64 // not in the status packet; for logs and tests
}

func (m *Manager) Stats() Stats {
	m.mu.Lock()
	st := Stats{Bound: m.addrSet && !m.draining, Open: uint64(len(m.sessions))}
	if st.Bound {
		st.Addr = m.addr
	}
	m.mu.Unlock()
	t := m.o.Policy.Table()
	st.Accepted = m.accepted.Load()
	st.RefusedPolicy = m.refusedPolicy.Load()
	st.HandshakeTimeouts = m.handshakeTimeouts.Load()
	st.RefusedNoTLS = m.refusedNoTLS.Load()
	st.RefusedGlobal = m.o.Limiter.Refused(admission.RefusedGlobal)
	st.RefusedPerPeer = m.o.Limiter.Refused(admission.RefusedRule)
	st.RefusedPending = m.o.Limiter.Refused(admission.RefusedPending)
	st.DialFailures = m.dialFail.Load()
	st.BytesToBackend, st.BytesToPeer = m.bytesToBackend.Load(), m.bytesToPeer.Load()
	st.ClosedByReload, st.ClosedByAddrChange = m.closedReload.Load(), m.closedAddr.Load()
	st.PolicyGeneration, st.PolicyRules = t.Gen, uint64(t.Len())
	return st
}

// SetAddress makes a the address that is served. The same address is a
// no-op, so live sessions survive repeated Up events. A different address
// first stops serving the old one and closes every session bound to it
// (counted in ClosedByAddrChange), then runs apply (which moves the NIC
// address) and only then serves the new one. SYNs arriving in between are
// refused.
func (m *Manager) SetAddress(a netip.Addr, apply func(netip.Addr) error) (changed bool, err error) {
	m.mu.Lock()
	if m.addrSet && m.addr == a {
		m.mu.Unlock()
		return false, nil
	}
	m.addrSet = false
	victims := m.sessionList()
	m.mu.Unlock()
	for _, ss := range victims {
		if ss.closeWith("address changed", true) {
			m.closedAddr.Add(1)
			m.o.Log.Warn("address changed; closed live session", "peer", ss.peer, "new", a)
		}
	}
	if err := apply(a); err != nil {
		return true, err
	}
	m.mu.Lock()
	m.addr, m.addrSet = a, true
	m.mu.Unlock()
	return true, nil
}

func (m *Manager) sessionList() []*session {
	l := make([]*session, 0, len(m.sessions))
	for ss := range m.sessions {
		l = append(l, ss)
	}
	return l
}

// Reload reads the policy through read and publishes it with requireTLS as one
// table, so that no peer is ever admitted under the new rules and the old TLS
// setting, or the reverse. A bad file keeps the old table and changes nothing.
// Otherwise every live session whose peer no longer maps to the loopback source
// it was dialed from (remapped, or no rule) is closed, and so is every session
// admitted without the TLS check if the check is now on. A session that stays
// now counts against the rule its peer matches, so a narrowed or merged rule's
// per-rule limit covers it.
func (m *Manager) Reload(read func() ([]byte, error), requireTLS bool) error {
	if err := m.o.Policy.Reload(read, requireTLS); err != nil {
		return err
	}
	// The new table is stored before the lock is taken, and a session is
	// registered under the lock after re-checking the table: a session is
	// either in this sweep or was admitted against the new table.
	m.mu.Lock()
	t := m.o.Policy.Table()
	var victims []*session
	for ss := range m.sessions {
		if r, ok := t.Lookup(ss.peer); !ok || r.Source != ss.source || t.RequireTLS && !ss.requireTLS {
			victims = append(victims, ss)
		} else {
			ss.permit.Move(r.Prefix)
		}
	}
	m.mu.Unlock()
	for _, ss := range victims {
		if ss.closeWith("policy reload", true) {
			m.closedReload.Add(1)
			m.o.Log.Warn("policy reload closed live session", "peer", ss.peer, "source", ss.source)
		}
	}
	return nil
}

// Drain stops accepting (new SYNs get an RST), waits up to timeout for the
// sessions and dials in progress to finish, then closes whatever is left. It
// returns how many sessions it had to close.
func (m *Manager) Drain(timeout time.Duration) (forced int) {
	m.mu.Lock()
	m.draining = true
	m.checkIdleLocked()
	m.mu.Unlock()
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-m.idle:
		return 0
	case <-t.C:
	}
	m.mu.Lock()
	victims := m.sessionList()
	m.mu.Unlock()
	for _, ss := range victims {
		if ss.closeWith("drain timeout", true) {
			forced++
		}
	}
	m.cancel() // ends backend dials still in progress
	// A handshake may need the caller to close the device before it can
	// return. Waiting for it here would keep the device open.
	return forced
}

// Done closes once shutdown has started and all admitted handlers have returned.
func (m *Manager) Done() <-chan struct{} { return m.idle }

// Close stops everything at once.
func (m *Manager) Close() {
	m.mu.Lock()
	m.draining = true
	m.checkIdleLocked()
	victims := m.sessionList()
	m.mu.Unlock()
	m.cancel()
	for _, ss := range victims {
		ss.closeWith("shutdown", true)
	}
}

func (m *Manager) checkIdleLocked() {
	if m.draining && m.active == 0 && !m.idleDone {
		m.idleDone = true
		close(m.idle)
	}
}

func (m *Manager) finish() {
	m.mu.Lock()
	m.active--
	m.checkIdleLocked()
	m.mu.Unlock()
}

func (m *Manager) keepalive() netstack.Keepalive {
	k := time.Duration(m.keepaliveEvery.Load())
	return netstack.Keepalive{Idle: k, Interval: k, Count: keepaliveProbes, UserTimeout: k * (1 + keepaliveProbes)}
}

// keepaliveProbes unanswered probes end a connection: it is declared dead
// after idle + 3 intervals. The same bound applies to unacknowledged data
// (the user timeout), so a peer that vanishes is noticed within
// 4 x keepalive whether its session was idle or busy. This is what ends the
// backend of a revoked client: the server's own tunnel stays up, so the
// helper has no other signal that the peer is gone.
const keepaliveProbes = 3

func (m *Manager) dialBackend(ctx context.Context, src netip.Addr, backend netip.AddrPort) (net.Conn, error) {
	k := time.Duration(m.keepaliveEvery.Load())
	d := net.Dialer{
		LocalAddr:       &net.TCPAddr{IP: src.AsSlice()},
		KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: k, Interval: k, Count: keepaliveProbes},
	}
	return d.DialContext(ctx, "tcp4", backend.String())
}

// HandleSYN decides one connection request and, when it is admitted, runs
// the session to its end. It is called on the forwarder's goroutine for the
// request, so it may block.
func (m *Manager) HandleSYN(s SYN) {
	local, remote := s.Local(), s.Remote()
	m.mu.Lock()
	serving := m.addrSet && !m.draining && m.addr == local.Addr() && m.o.Port == local.Port()
	m.mu.Unlock()
	if !serving {
		s.Reject() // not our address or port, or draining: a closed port
		return
	}
	peer := remote.Addr()
	rule, ok := m.o.Policy.Lookup(peer)
	if !ok {
		m.refusedPolicy.Add(1)
		if ok, n := m.logRefused.allow(); ok {
			m.o.Log.Warn("refused at SYN: peer matches no policy rule", "peer", peer, "suppressed", n)
		}
		s.Reject()
		return
	}
	permit, why := m.o.Limiter.Acquire(rule.Prefix)
	if why != admission.Granted {
		if ok, n := m.logRefused.allow(); ok {
			m.o.Log.Warn("refused at SYN: "+why.String(), "peer", peer, "rule", rule.Prefix, "suppressed", n)
		}
		s.Reject()
		return
	}
	defer permit.Release()
	m.mu.Lock()
	if m.draining {
		m.mu.Unlock()
		s.Reject()
		return
	}
	m.active++
	m.mu.Unlock()
	defer m.finish()

	b, err := m.connectBackend(rule.Source)
	permit.DialDone()
	if err != nil {
		m.dialFail.Add(1)
		if ok, n := m.logDial.allow(); ok {
			args := []any{"peer", peer, "source", rule.Source, "err", err, "suppressed", n}
			if errors.Is(err, syscall.EADDRNOTAVAIL) {
				// Linux routes all of 127.0.0.0/8 to the loopback interface; FreeBSD and
				// others have only the addresses configured on it.
				args = append(args, "hint", fmt.Sprintf("the source address isn't on a local interface: "+
					"add it to the loopback interface, for example ifconfig lo0 alias %s/32 on FreeBSD", rule.Source))
			}
			m.o.Log.Error("backend dial failed", args...)
		}
		s.Reject()
		return
	}

	ss := &session{peer: peer, source: rule.Source, local: local.Addr(), b: b, permit: permit}
	m.mu.Lock()
	t := m.o.Policy.Table()
	cur, still := t.Lookup(peer)
	valid := m.addrSet && !m.draining && m.addr == local.Addr() && still && cur.Source == rule.Source
	if valid {
		permit.Move(cur.Prefix) // a reload during the dial may have changed the rule, not the source
		// The TLS check comes from the table the session is registered under; a
		// later reload that turns it on closes the session if it skipped the check.
		ss.requireTLS = t.RequireTLS
		m.sessions[ss] = struct{}{}
	}
	m.mu.Unlock()
	if !valid { // the address, the policy or the helper changed during the dial
		_ = b.Close()
		s.Reject()
		return
	}
	defer m.remove(ss)

	// The peer's handshake gets the setup timeout too: a peer that sent one SYN
	// must not hold a session slot and a PostgreSQL backend for minutes.
	c, err := s.Accept(m.keepalive(), time.Duration(m.setupTimeout.Load()))
	if err != nil {
		if Exhausted(err) {
			m.bo.Failed()
		}
		_ = b.Close()
		if errors.Is(err, netstack.ErrHandshakeTimeout) {
			m.handshakeTimeouts.Add(1)
			if ok, n := m.logRefused.allow(); ok {
				m.o.Log.Warn("peer did not complete the handshake in time", "peer", peer, "suppressed", n)
			}
			return
		}
		m.o.Log.Error("accept failed", "peer", peer, "err", err)
		return
	}
	if !ss.attach(c) { // closed (reload, address change, drain) before the handshake finished
		ss.dispose(c)
		return
	}
	if ss.requireTLS {
		// A session closed meanwhile (reload, address change, drain) was counted there.
		if why := m.startTLS(ss); why != "" {
			if !ss.closeWith("no TLS", false) {
				return
			}
			m.refusedNoTLS.Add(1)
			if ok, n := m.logNoTLS.allow(); ok {
				m.o.Log.Warn("refused: "+why, "peer", peer, "source", rule.Source, "suppressed", n)
			}
			return
		}
	}
	m.accepted.Add(1)
	m.o.Log.Info("session", "peer", peer, "source", rule.Source)
	m.relay(ss)
	m.o.Log.Info("session closed", "peer", peer, "source", rule.Source, "reason", ss.reason(),
		"bytes_from_peer", ss.up.Load(), "bytes_to_peer", ss.down.Load())
}

// connectBackend dials from src, waiting at the backoff gate first and
// retrying while the failure is resource exhaustion, all within the setup
// timeout. Any other failure is final: no other source is tried.
func (m *Manager) connectBackend(src netip.Addr) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(m.ctx, time.Duration(m.setupTimeout.Load()))
	defer cancel()
	for {
		if err := m.bo.Wait(ctx); err != nil {
			return nil, err
		}
		b, err := m.dial(ctx, src, m.o.Backend)
		if err == nil {
			m.bo.OK()
			return b, nil
		}
		if !Exhausted(err) {
			return nil, err
		}
		d := m.bo.Failed()
		m.o.Log.Warn("backend dial: out of descriptors or buffers; backing off", "err", err, "delay", d)
	}
}

func (m *Manager) remove(ss *session) {
	ss.closeWith("done", false)
	m.mu.Lock()
	delete(m.sessions, ss)
	m.mu.Unlock()
}

type session struct {
	peer, source, local netip.Addr
	b                   net.Conn
	permit              *admission.Permit // released by the admission path; moved by Reload
	requireTLS          bool              // set once, under Manager.mu, before the session is registered
	up, down            atomic.Uint64     // bytes peer to backend, backend to peer

	mu     sync.Mutex
	c      net.Conn
	closed bool
	abort  bool // the helper ended it on purpose: reset, do not close gracefully
	why    string
}

// attach gives the session its tunnel side; false if it was already closed.
func (s *session) attach(c net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.c = c
	return true
}

// closeWith closes both sides and reports whether this call did it (the
// first reason wins and is the one counted and logged). abort resets the
// tunnel side (RST) instead of a graceful close; used when the helper ends
// a session on purpose.
func (s *session) closeWith(why string, abort bool) bool {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return false
	}
	s.closed, s.why, s.abort = true, why, abort
	c := s.c
	s.mu.Unlock()
	_ = s.b.Close()
	if a, ok := c.(interface{ Abort() }); ok && abort {
		a.Abort() // revoked: tell the peer with an RST right now
	} else if c != nil {
		_ = c.Close()
	}
	return true
}

// dispose closes a tunnel connection that arrived after the session was
// already closed, the way the session was closed.
func (s *session) dispose(c net.Conn) {
	s.mu.Lock()
	abort := s.abort
	s.mu.Unlock()
	if a, ok := c.(interface{ Abort() }); ok && abort {
		a.Abort()
		return
	}
	_ = c.Close()
}

func (s *session) reason() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.why
}

func (m *Manager) relay(ss *session) {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		m.pipe(ss, ss.b, ss.c, &ss.up, &m.bytesToBackend)
	}()
	m.pipe(ss, ss.c, ss.b, &ss.down, &m.bytesToPeer)
	wg.Wait()
}

type closeWriter interface{ CloseWrite() error }

type countWriter struct {
	w    io.Writer
	a, b *atomic.Uint64
}

func (c countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.a.Add(uint64(n))
	c.b.Add(uint64(n))
	return n, err
}

var bufPool = sync.Pool{New: func() any { b := make([]byte, 32<<10); return &b }}

// pipe copies src to dst. At EOF it half-closes dst (the other direction may
// still be flowing); on any error it closes the whole session, which ends the
// other direction too. Bytes count as they are written, so partial progress
// before an error is included.
func (m *Manager) pipe(ss *session, dst, src net.Conn, per, total *atomic.Uint64) {
	bp := bufPool.Get().(*[]byte)
	defer bufPool.Put(bp)
	_, err := io.CopyBuffer(countWriter{dst, per, total}, struct{ io.Reader }{src}, *bp)
	if cw, ok := dst.(closeWriter); ok && err == nil {
		if err := cw.CloseWrite(); err != nil {
			// The other side may wait forever for the FIN before replying.
			ss.closeWith("half-close failed", false)
		}
		return
	}
	ss.closeWith("copy ended: error", false)
}
