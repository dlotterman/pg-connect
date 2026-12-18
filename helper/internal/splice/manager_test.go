package splice

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"pg-connect/helper/internal/admission"
	"pg-connect/helper/internal/netstack"
	"pg-connect/helper/internal/policy"
)

var (
	svcAddr = netip.MustParseAddr("fd00:0:1::1")
	peerA   = netip.MustParseAddrPort("[fd20:0:ff:a::1]:40001")
	peerB   = netip.MustParseAddrPort("[fd20:0:ff:b::1]:40002")
	peerC   = netip.MustParseAddrPort("[fd20:0:ff:c::1]:40003") // not in the policy
)

// fakeSYN is a connection request whose "tunnel side" is a loopback TCP
// connection: Accept returns one end and the test holds the other (peer).
type fakeSYN struct {
	local, remote netip.AddrPort
	peer          net.Conn // the test's end, set by Accept
	result        chan string
	accept        func() (net.Conn, error)
	handshake     time.Duration // what Accept was given
}

func (s *fakeSYN) Local() netip.AddrPort  { return s.local }
func (s *fakeSYN) Remote() netip.AddrPort { return s.remote }
func (s *fakeSYN) Reject()                { s.result <- "reject" }
func (s *fakeSYN) Accept(_ netstack.Keepalive, handshake time.Duration) (net.Conn, error) {
	s.handshake = handshake
	if s.accept != nil {
		return s.accept()
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	defer l.Close()
	var srv net.Conn
	done := make(chan error, 1)
	go func() { var e error; srv, e = l.Accept(); done <- e }()
	s.peer, err = net.Dial("tcp", l.Addr().String())
	if err != nil {
		return nil, err
	}
	if err := <-done; err != nil {
		return nil, err
	}
	s.result <- "accept"
	return srv, nil
}

type env struct {
	t        *testing.T
	m        *Manager
	pol      *policy.Live
	polText  *string
	lim      *admission.Limiter
	backend  net.Listener
	backends chan net.Conn // every accepted backend connection
	nBackend atomic.Int64
}

const defaultPolicy = "fd20:0:ff:a::/64 127.0.1.17\nfd20:0:ff:b::/64 127.0.1.18\n"

// requireSources skips the test where the policies' source addresses aren't
// local: Linux routes all of 127.0.0.0/8 to the loopback interface, FreeBSD
// has only the addresses configured on lo0.
func requireSources(t *testing.T) {
	t.Helper()
	for _, a := range []string{"127.0.1.17", "127.0.1.18", "127.0.1.50", "127.0.1.99"} {
		l, err := net.Listen("tcp", a+":0")
		if errors.Is(err, syscall.EADDRNOTAVAIL) {
			t.Skipf("%s is not a local address: ifconfig lo0 alias %s/32", a, a)
		}
		if err != nil {
			t.Fatal(err)
		}
		l.Close()
	}
}

// newEnv starts a loopback backend that echoes, and a Manager serving svcAddr.
func newEnv(t *testing.T, lim admission.Limits, setup time.Duration) *env {
	t.Helper()
	requireSources(t)
	e := &env{t: t, backends: make(chan net.Conn, 64)}
	var err error
	e.backend, err = net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.backend.Close() })
	go func() {
		for {
			c, err := e.backend.Accept()
			if err != nil {
				return
			}
			e.nBackend.Add(1)
			select {
			case e.backends <- c:
			default: // only tests that look at backend sockets read the channel
			}
			go func() { // echo, half-close aware
				io.Copy(c, c)
				c.(*net.TCPConn).CloseWrite()
			}()
		}
	}()
	text := defaultPolicy
	e.polText = &text
	e.pol, err = policy.Load(e.readPolicy, false)
	if err != nil {
		t.Fatal(err)
	}
	e.lim = admission.New(lim)
	e.m = New(Options{
		Backend: netip.MustParseAddrPort(e.backend.Addr().String()), Port: 5432,
		SetupTimeout: setup, Keepalive: 15 * time.Second, Policy: e.pol, Limiter: e.lim,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if _, err := e.m.SetAddress(svcAddr, func(netip.Addr) error { return nil }); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.m.Close)
	return e
}

func (e *env) readPolicy() ([]byte, error) { return []byte(*e.polText), nil }

func (e *env) syn(remote netip.AddrPort) *fakeSYN {
	return &fakeSYN{local: netip.AddrPortFrom(svcAddr, 5432), remote: remote, result: make(chan string, 4)}
}

// open runs HandleSYN in the background and waits for its first decision.
func (e *env) open(s *fakeSYN) (decision string, finished chan struct{}) {
	finished = make(chan struct{})
	go func() { defer close(finished); e.m.HandleSYN(s) }()
	select {
	case d := <-s.result:
		return d, finished
	case <-time.After(5 * time.Second):
		e.t.Fatal("no decision")
		return "", nil
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func (e *env) idle() bool {
	p, o, r := e.lim.Counts()
	return p == 0 && o == 0 && r == 0 && e.m.Stats().Open == 0
}

func TestUnknownPeerRSTNoBackend(t *testing.T) {
	e := newEnv(t, admission.Limits{Pending: 4, Global: 4, PerRule: 4}, time.Second)
	s := e.syn(peerC)
	d, fin := e.open(s)
	<-fin
	if d != "reject" {
		t.Fatalf("unknown peer: %s", d)
	}
	if e.nBackend.Load() != 0 {
		t.Fatal("backend was dialed for an unknown peer")
	}
	st := e.m.Stats()
	if st.RefusedPolicy != 1 || st.Accepted != 0 || st.DialFailures != 0 {
		t.Fatalf("%+v", st)
	}
	if !e.idle() {
		t.Fatal("permits leaked")
	}
}

func TestWrongAddressPortAndDraining(t *testing.T) {
	e := newEnv(t, admission.Limits{Pending: 4, Global: 4, PerRule: 4}, time.Second)
	for name, local := range map[string]netip.AddrPort{
		"wrong port":    netip.AddrPortFrom(svcAddr, 5433),
		"wrong address": netip.AddrPortFrom(netip.MustParseAddr("fd00:0:1::2"), 5432),
	} {
		s := e.syn(peerA)
		s.local = local
		d, fin := e.open(s)
		<-fin
		if d != "reject" {
			t.Errorf("%s: %s", name, d)
		}
	}
	if e.nBackend.Load() != 0 || e.m.Stats().RefusedPolicy != 0 {
		t.Fatal("not-our-service SYN reached admission")
	}
}

func TestSessionFromMappedSourceAndByteCounts(t *testing.T) {
	e := newEnv(t, admission.Limits{Pending: 4, Global: 4, PerRule: 4}, 2*time.Second)
	s := e.syn(peerA)
	d, fin := e.open(s)
	if d != "accept" {
		t.Fatal(d)
	}
	bc := <-e.backends
	if got := bc.RemoteAddr().(*net.TCPAddr).IP.String(); got != "127.0.1.17" {
		t.Fatalf("backend saw source %s, want 127.0.1.17", got)
	}
	waitFor(t, "session counted", func() bool { return e.m.Stats().Accepted == 1 })
	if st := e.m.Stats(); st.Open != 1 {
		t.Fatalf("%+v", st)
	}
	// Echo 1 MiB, half-close from the peer, read it back to EOF.
	payload := make([]byte, 1<<20)
	rand.Read(payload)
	go func() { s.peer.Write(payload); s.peer.(*net.TCPConn).CloseWrite() }()
	got, err := io.ReadAll(s.peer)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("echo mismatch: %d bytes, %v", len(got), err)
	}
	s.peer.Close()
	select {
	case <-fin:
	case <-time.After(5 * time.Second):
		t.Fatal("session did not end")
	}
	st := e.m.Stats()
	if st.BytesToBackend != 1<<20 || st.BytesToPeer != 1<<20 || st.Open != 0 {
		t.Fatalf("%+v", st)
	}
	if !e.idle() {
		t.Fatal("permits leaked")
	}
}

func TestLimitsRefuseAtSYN(t *testing.T) {
	e := newEnv(t, admission.Limits{Pending: 4, Global: 3, PerRule: 2}, 2*time.Second)
	var peers []*fakeSYN
	var fins []chan struct{}
	for i := 0; i < 2; i++ {
		s := e.syn(peerA)
		d, fin := e.open(s)
		if d != "accept" {
			t.Fatal(d)
		}
		peers, fins = append(peers, s), append(fins, fin)
	}
	before := e.nBackend.Load()
	// Third from peer A: per-rule limit; no backend dial.
	s := e.syn(peerA)
	d, fin := e.open(s)
	<-fin
	if d != "reject" || e.nBackend.Load() != before {
		t.Fatalf("per-peer: %s, backends %d->%d", d, before, e.nBackend.Load())
	}
	// Peer B takes the last global slot; then a second B hits the global limit.
	sb := e.syn(peerB)
	if d, fin := e.open(sb); d != "accept" {
		t.Fatal(d)
	} else {
		peers, fins = append(peers, sb), append(fins, fin)
	}
	s = e.syn(peerB)
	d, fin = e.open(s)
	<-fin
	if d != "reject" {
		t.Fatalf("global: %s", d)
	}
	st := e.m.Stats()
	if st.RefusedPerPeer != 1 || st.RefusedGlobal != 1 || st.RefusedPending != 0 || st.Open != 3 {
		t.Fatalf("%+v", st)
	}
	// Closing one session frees exactly its permits.
	peers[0].peer.Close()
	<-fins[0]
	waitFor(t, "permit release", func() bool { _, o, _ := e.lim.Counts(); return o == 2 })
	if d, fin := e.open(e.syn(peerA)); d != "accept" {
		t.Fatalf("after release: %s", d)
	} else {
		defer func() { <-fin }()
	}
	e.m.Close()
	for _, f := range fins[1:] {
		<-f
	}
	waitFor(t, "all permits back", e.idle)
}

func TestPendingLimit(t *testing.T) {
	e := newEnv(t, admission.Limits{Pending: 1, Global: 10, PerRule: 10}, 3*time.Second)
	release := make(chan struct{})
	e.m.dial = func(ctx context.Context, src netip.Addr, b netip.AddrPort) (net.Conn, error) {
		select { // a dial that hangs
		case <-release:
			return nil, errors.New("released")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	s1 := e.syn(peerA)
	fin1 := make(chan struct{})
	go func() { defer close(fin1); e.m.HandleSYN(s1) }()
	waitFor(t, "dial in progress", func() bool { p, _, _ := e.lim.Counts(); return p == 1 })
	s2 := e.syn(peerB)
	d, fin := e.open(s2)
	<-fin
	if d != "reject" || e.m.Stats().RefusedPending != 1 {
		t.Fatalf("%s %+v", d, e.m.Stats())
	}
	close(release)
	<-fin1
	if r := <-s1.result; r != "reject" {
		t.Fatal(r)
	}
	st := e.m.Stats()
	if st.DialFailures != 1 || !e.idle() {
		t.Fatalf("%+v idle=%v", st, e.idle())
	}
}

func TestBackendDialFailureRejectsAndReleases(t *testing.T) {
	e := newEnv(t, admission.Limits{Pending: 4, Global: 4, PerRule: 4}, time.Second)
	e.backend.Close() // nothing listens any more
	d, fin := e.open(e.syn(peerA))
	<-fin
	st := e.m.Stats()
	if d != "reject" || st.DialFailures != 1 || st.Accepted != 0 || !e.idle() {
		t.Fatalf("%s %+v", d, st)
	}
}

// No fallback: if binding the mapped source fails, the connection fails and
// no other source is tried.
func TestNoSourceFallback(t *testing.T) {
	e := newEnv(t, admission.Limits{Pending: 4, Global: 4, PerRule: 4}, time.Second)
	var sources []netip.Addr
	e.m.dial = func(ctx context.Context, src netip.Addr, b netip.AddrPort) (net.Conn, error) {
		sources = append(sources, src)
		return nil, &net.OpError{Op: "dial", Err: syscall.EADDRNOTAVAIL}
	}
	d, fin := e.open(e.syn(peerA))
	<-fin
	if d != "reject" || len(sources) != 1 || sources[0].String() != "127.0.1.17" {
		t.Fatalf("%s %v", d, sources)
	}
}

func TestSetupTimeout(t *testing.T) {
	e := newEnv(t, admission.Limits{Pending: 4, Global: 4, PerRule: 4}, 100*time.Millisecond)
	e.m.dial = func(ctx context.Context, src netip.Addr, b netip.AddrPort) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	t0 := time.Now()
	d, fin := e.open(e.syn(peerA))
	<-fin
	if el := time.Since(t0); d != "reject" || el < 90*time.Millisecond || el > 2*time.Second {
		t.Fatalf("%s after %v", d, el)
	}
	if !e.idle() {
		t.Fatal("permits leaked")
	}
}

func TestReloadClosesRemappedAndRemoved(t *testing.T) {
	e := newEnv(t, admission.Limits{Pending: 8, Global: 8, PerRule: 8}, 2*time.Second)
	open := func(p netip.AddrPort) (*fakeSYN, chan struct{}) {
		s := e.syn(p)
		d, fin := e.open(s)
		if d != "accept" {
			t.Fatal(d)
		}
		return s, fin
	}
	sA, finA := open(peerA)
	sB, finB := open(peerB)
	// Unchanged policy text: nothing closes, generation bumps.
	if err := e.m.Reload(e.readPolicy, false); err != nil {
		t.Fatal(err)
	}
	if st := e.m.Stats(); st.ClosedByReload != 0 || st.Open != 2 || st.PolicyGeneration != 2 || st.PolicyRules != 2 {
		t.Fatalf("%+v", st)
	}
	// A is remapped to another source, B stays but gets a broader prefix with
	// the same source: only A closes.
	*e.polText = "fd20:0:ff:a::/64 127.0.1.99\nfd20:0:ff::/48 127.0.1.18\n"
	if err := e.m.Reload(e.readPolicy, false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-finA:
	case <-time.After(3 * time.Second):
		t.Fatal("remapped session still open")
	}
	if st := e.m.Stats(); st.ClosedByReload != 1 || st.Open != 1 || st.PolicyGeneration != 3 {
		t.Fatalf("%+v", st)
	}
	// The peer side of A sees the close.
	sA.peer.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := sA.peer.Read(make([]byte, 1)); err == nil {
		t.Fatal("peer A not closed")
	}
	// A bad file keeps the table and the session; B is removed by a good file.
	*e.polText = "fd20:0:ff:a::/64 127.0.0.1\n"
	if err := e.m.Reload(e.readPolicy, false); err == nil {
		t.Fatal("bad policy accepted")
	}
	if st := e.m.Stats(); st.ClosedByReload != 1 || st.Open != 1 || st.PolicyGeneration != 3 || st.PolicyRules != 2 {
		t.Fatalf("bad file changed state: %+v", st)
	}
	*e.polText = "fd20:0:ff:a::/64 127.0.1.99\n"
	if err := e.m.Reload(e.readPolicy, false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-finB:
	case <-time.After(3 * time.Second):
		t.Fatal("removed peer's session still open")
	}
	sB.peer.Close()
	if st := e.m.Stats(); st.ClosedByReload != 2 || st.PolicyRules != 1 {
		t.Fatalf("%+v", st)
	}
	waitFor(t, "permits back", e.idle)
	// And the removed peer is now refused at SYN.
	d, fin := e.open(e.syn(peerB))
	<-fin
	if d != "reject" {
		t.Fatal(d)
	}
}

// A reload while a backend dial is in flight must not let a stale admission
// through.
func TestReloadDuringDial(t *testing.T) {
	e := newEnv(t, admission.Limits{Pending: 4, Global: 4, PerRule: 4}, 3*time.Second)
	inDial, release := make(chan struct{}), make(chan struct{})
	real := e.m.dial
	e.m.dial = func(ctx context.Context, src netip.Addr, b netip.AddrPort) (net.Conn, error) {
		close(inDial)
		<-release
		return real(ctx, src, b)
	}
	s := e.syn(peerA)
	fin := make(chan struct{})
	go func() { defer close(fin); e.m.HandleSYN(s) }()
	<-inDial
	*e.polText = "fd20:0:ff:a::/64 127.0.1.50\n"
	if err := e.m.Reload(e.readPolicy, false); err != nil {
		t.Fatal(err)
	}
	close(release)
	<-fin
	if r := <-s.result; r != "reject" {
		t.Fatalf("stale admission: %s", r)
	}
	waitFor(t, "permits back", e.idle)
}

func TestAddressChange(t *testing.T) {
	e := newEnv(t, admission.Limits{Pending: 4, Global: 4, PerRule: 4}, 2*time.Second)
	s := e.syn(peerA)
	d, fin := e.open(s)
	if d != "accept" {
		t.Fatal(d)
	}
	applied := 0
	apply := func(netip.Addr) error { applied++; return nil }
	// Same address: no-op, session stays, apply not called.
	if changed, err := e.m.SetAddress(svcAddr, apply); err != nil || changed || applied != 0 {
		t.Fatalf("same address: %v %v %d", changed, err, applied)
	}
	if st := e.m.Stats(); st.Open != 1 || st.ClosedByAddrChange != 0 || !st.Bound || st.Addr != svcAddr {
		t.Fatalf("%+v", st)
	}
	// New address: sessions on the old one close, counted; then it serves anew.
	na := netip.MustParseAddr("fd00:0:2::1")
	if changed, err := e.m.SetAddress(na, apply); err != nil || !changed || applied != 1 {
		t.Fatalf("new address: %v %v %d", changed, err, applied)
	}
	select {
	case <-fin:
	case <-time.After(3 * time.Second):
		t.Fatal("old session still open")
	}
	st := e.m.Stats()
	if st.ClosedByAddrChange != 1 || st.Open != 0 || st.Addr != na || !st.Bound {
		t.Fatalf("%+v", st)
	}
	// A SYN for the old address is refused, one for the new address works.
	if d, fin := e.open(e.syn(peerA)); d != "reject" {
		t.Fatal("old address still served:", d)
	} else {
		<-fin
	}
	n := e.syn(peerA)
	n.local = netip.AddrPortFrom(na, 5432)
	if d, fin := e.open(n); d != "accept" {
		t.Fatal(d)
	} else {
		n.peer.Close()
		<-fin
	}
	// A failing apply leaves the helper unbound.
	if _, err := e.m.SetAddress(netip.MustParseAddr("fd00:0:3::1"), func(netip.Addr) error { return errors.New("boom") }); err == nil {
		t.Fatal("apply error swallowed")
	}
	if e.m.Stats().Bound {
		t.Fatal("bound after failed apply")
	}
	waitFor(t, "permits back", e.idle)
}

func TestDrainWaitsThenForces(t *testing.T) {
	e := newEnv(t, admission.Limits{Pending: 4, Global: 4, PerRule: 4}, 2*time.Second)
	s := e.syn(peerA)
	d, fin := e.open(s)
	if d != "accept" {
		t.Fatal(d)
	}
	// Session ends by itself during the drain: nothing forced.
	go func() { time.Sleep(200 * time.Millisecond); s.peer.Close() }()
	t0 := time.Now()
	if forced := e.m.Drain(3 * time.Second); forced != 0 {
		t.Fatalf("forced %d", forced)
	}
	if el := time.Since(t0); el < 150*time.Millisecond || el > 2*time.Second {
		t.Fatalf("drain took %v", el)
	}
	<-fin
	// While draining, new SYNs are refused and the listener reports unbound.
	if d, fin := e.open(e.syn(peerA)); d != "reject" {
		t.Fatal(d)
	} else {
		<-fin
	}
	if e.m.Stats().Bound {
		t.Fatal("bound while draining")
	}

	// A session that outlives the deadline is closed.
	e2 := newEnv(t, admission.Limits{Pending: 4, Global: 4, PerRule: 4}, 2*time.Second)
	s2 := e2.syn(peerA)
	d, fin2 := e2.open(s2)
	if d != "accept" {
		t.Fatal(d)
	}
	t0 = time.Now()
	if forced := e2.m.Drain(300 * time.Millisecond); forced != 1 {
		t.Fatalf("forced %d", forced)
	}
	if el := time.Since(t0); el < 250*time.Millisecond || el > 3*time.Second {
		t.Fatalf("drain took %v", el)
	}
	<-fin2
	s2.peer.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := s2.peer.Read(make([]byte, 1)); err == nil {
		t.Fatal("peer not closed")
	}
	waitFor(t, "permits back", e2.idle)
	// Drain with nothing open returns at once.
	e3 := newEnv(t, admission.Limits{Pending: 1, Global: 1, PerRule: 1}, time.Second)
	t0 = time.Now()
	if e3.m.Drain(5*time.Second) != 0 || time.Since(t0) > time.Second {
		t.Fatal("idle drain slow")
	}
}

// Accept fails after the backend was dialed: backend closed, permits back,
// stack-level RST already sent by Accept.
func TestAcceptFailureReleasesEverything(t *testing.T) {
	e := newEnv(t, admission.Limits{Pending: 4, Global: 4, PerRule: 4}, time.Second)
	s := e.syn(peerA)
	s.accept = func() (net.Conn, error) { return nil, netstack.ErrNoBuffers }
	fin := make(chan struct{})
	go func() { defer close(fin); e.m.HandleSYN(s) }()
	<-fin
	bc := <-e.backends
	bc.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := bc.Read(make([]byte, 1)); err == nil {
		t.Fatal("backend connection left open")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("backend connection left open")
	}
	waitFor(t, "permits back", e.idle)
	if e.m.bo.delay == 0 {
		t.Fatal("ENOBUFS did not engage the backoff")
	}
}

// A peer that doesn't finish its handshake within the setup timeout gives back
// its backend connection and its permits, and is counted, without the
// resource backoff.
func TestHandshakeTimeoutReleasesEverything(t *testing.T) {
	e := newEnv(t, admission.Limits{Pending: 4, Global: 4, PerRule: 4}, 1500*time.Millisecond)
	s := e.syn(peerA)
	s.accept = func() (net.Conn, error) { return nil, netstack.ErrHandshakeTimeout }
	fin := make(chan struct{})
	go func() { defer close(fin); e.m.HandleSYN(s) }()
	<-fin
	if s.handshake != 1500*time.Millisecond {
		t.Fatalf("handshake bound %v, want the setup timeout", s.handshake)
	}
	bc := <-e.backends
	bc.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := bc.Read(make([]byte, 1)); err == nil {
		t.Fatal("backend connection left open")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("backend connection left open")
	}
	waitFor(t, "permits back", e.idle)
	if st := e.m.Stats(); st.HandshakeTimeouts != 1 || st.Open != 0 {
		t.Fatalf("stats %+v", st)
	}
	if e.m.bo.delay != 0 {
		t.Fatal("a handshake timeout engaged the resource backoff")
	}
}

// EMFILE on the backend dial: back off 10 ms, 20 ms, ... and retry within
// the setup timeout; a later success clears the gate.
func TestBackendDialRetriesOnEMFILE(t *testing.T) {
	e := newEnv(t, admission.Limits{Pending: 4, Global: 4, PerRule: 4}, 5*time.Second)
	real := e.m.dial
	var calls []time.Time
	e.m.dial = func(ctx context.Context, src netip.Addr, b netip.AddrPort) (net.Conn, error) {
		calls = append(calls, time.Now())
		if len(calls) <= 3 {
			return nil, &net.OpError{Op: "dial", Err: &os_SyscallError{syscall.EMFILE}}
		}
		return real(ctx, src, b)
	}
	s := e.syn(peerA)
	d, fin := e.open(s)
	if d != "accept" || len(calls) != 4 {
		t.Fatalf("%s after %d dials", d, len(calls))
	}
	if g1, g2, g3 := calls[1].Sub(calls[0]), calls[2].Sub(calls[1]), calls[3].Sub(calls[2]); g1 < 10*time.Millisecond || g2 < 20*time.Millisecond || g3 < 40*time.Millisecond {
		t.Fatalf("gaps %v %v %v, want >= 10/20/40 ms", g1, g2, g3)
	}
	if e.m.bo.delay != 0 {
		t.Fatal("gate not cleared by the success")
	}
	s.peer.Close()
	<-fin
	// Persistent EMFILE ends at the setup timeout as an ordinary failure.
	e2 := newEnv(t, admission.Limits{Pending: 4, Global: 4, PerRule: 4}, 300*time.Millisecond)
	e2.m.dial = func(ctx context.Context, src netip.Addr, b netip.AddrPort) (net.Conn, error) {
		return nil, syscall.EMFILE
	}
	d, fin = e2.open(e2.syn(peerA))
	<-fin
	if d != "reject" || e2.m.Stats().DialFailures != 1 || !e2.idle() {
		t.Fatalf("%s %+v", d, e2.m.Stats())
	}
}

// os_SyscallError wraps an errno the way the net package does.
type os_SyscallError struct{ e syscall.Errno }

func (s *os_SyscallError) Error() string { return "dial: " + s.e.Error() }
func (s *os_SyscallError) Unwrap() error { return s.e }

func TestBackoffSchedule(t *testing.T) {
	now := time.Unix(1000, 0)
	b := &Backoff{now: func() time.Time { return now }}
	var got []time.Duration
	for i := 0; i < 10; i++ {
		got = append(got, b.Failed())
		now = now.Add(b.delay + time.Millisecond) // gate has opened again
	}
	want := []time.Duration{10, 20, 40, 80, 160, 320, 640, 1000, 1000, 1000}
	for i, w := range want {
		if got[i] != w*time.Millisecond {
			t.Fatalf("step %d: %v, want %v (all %v)", i, got[i], w*time.Millisecond, got)
		}
	}
	// A burst inside the window does not escalate.
	b.OK()
	d1 := b.Failed()
	d2 := b.Failed()
	d3 := b.Failed()
	if d1 != 10*time.Millisecond || d2 != d1 || d3 != d1 {
		t.Fatalf("burst: %v %v %v", d1, d2, d3)
	}
	b.OK()
	if err := b.Wait(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Wait honours the context.
	b.Failed()
	b.now = nil
	b.until = time.Now().Add(time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := b.Wait(ctx); err == nil {
		t.Fatal("Wait ignored the context")
	}
}

func TestExhausted(t *testing.T) {
	for _, e := range []error{syscall.EMFILE, syscall.ENFILE, syscall.ENOBUFS, netstack.ErrNoBuffers,
		&net.OpError{Err: &os_SyscallError{syscall.EMFILE}}, fmt.Errorf("wrapped: %w", syscall.ENFILE)} {
		if !Exhausted(e) {
			t.Errorf("%v not recognised", e)
		}
	}
	for _, e := range []error{syscall.ECONNREFUSED, syscall.EADDRNOTAVAIL, context.DeadlineExceeded, io.EOF} {
		if Exhausted(e) {
			t.Errorf("%v wrongly recognised", e)
		}
	}
}

func TestConcurrentChurnLeaksNothing(t *testing.T) {
	e := newEnv(t, admission.Limits{Pending: 16, Global: 12, PerRule: 6}, 2*time.Second)
	var wg sync.WaitGroup
	for g := 0; g < 24; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				p := []netip.AddrPort{peerA, peerB, peerC}[(g+i)%3]
				s := e.syn(p)
				fin := make(chan struct{})
				go func() { defer close(fin); e.m.HandleSYN(s) }()
				if <-s.result == "accept" {
					if i%5 == 0 {
						e.m.Reload(e.readPolicy, false) // churn the policy while sessions run
					}
					s.peer.Write([]byte("x"))
					s.peer.Close()
				}
				<-fin
			}
		}()
	}
	wg.Wait()
	waitFor(t, "all permits back", e.idle)
}

// abortConn counts Abort calls (what *netstack.Conn offers).
type abortConn struct {
	net.Conn
	aborts *atomic.Int32
}

func (a abortConn) Abort() { a.aborts.Add(1); a.Conn.Close() }

// Sessions the helper ends on purpose are reset (Abort); ones that end by
// themselves are closed gracefully.
func TestPurposefulCloseAborts(t *testing.T) {
	e := newEnv(t, admission.Limits{Pending: 4, Global: 4, PerRule: 4}, 2*time.Second)
	var aborts atomic.Int32
	mk := func() (*fakeSYN, chan struct{}) {
		s := e.syn(peerA)
		s.accept = func() (net.Conn, error) {
			l, _ := net.Listen("tcp", "127.0.0.1:0")
			defer l.Close()
			done := make(chan net.Conn, 1)
			go func() { c, _ := l.Accept(); done <- c }()
			s.peer, _ = net.Dial("tcp", l.Addr().String())
			s.result <- "accept"
			return abortConn{<-done, &aborts}, nil
		}
		fin := make(chan struct{})
		go func() { defer close(fin); e.m.HandleSYN(s) }()
		if r := <-s.result; r != "accept" {
			t.Fatal(r)
		}
		return s, fin
	}
	s, fin := mk()
	s.peer.Close() // natural end
	<-fin
	if aborts.Load() != 0 {
		t.Fatal("graceful end was aborted")
	}
	s, fin = mk()
	waitFor(t, "session counted", func() bool { return e.m.Stats().Accepted == 2 })
	*e.polText = "fd20:0:ff:a::/64 127.0.1.99\n"
	if err := e.m.Reload(e.readPolicy, false); err != nil {
		t.Fatal(err)
	}
	<-fin
	if aborts.Load() != 1 {
		t.Fatalf("reload close: %d aborts", aborts.Load())
	}
	s.peer.Close()
}

// A reload that lands while the handshake is still being completed closes
// the session before it has a tunnel connection; that connection is reset
// when it arrives.
func TestClosedBeforeAttachIsAborted(t *testing.T) {
	e := newEnv(t, admission.Limits{Pending: 4, Global: 4, PerRule: 4}, 2*time.Second)
	var aborts atomic.Int32
	inAccept, proceed := make(chan struct{}), make(chan struct{})
	s := e.syn(peerA)
	s.accept = func() (net.Conn, error) {
		close(inAccept)
		<-proceed
		l, _ := net.Listen("tcp", "127.0.0.1:0")
		defer l.Close()
		done := make(chan net.Conn, 1)
		go func() { c, _ := l.Accept(); done <- c }()
		s.peer, _ = net.Dial("tcp", l.Addr().String())
		return abortConn{<-done, &aborts}, nil
	}
	fin := make(chan struct{})
	go func() { defer close(fin); e.m.HandleSYN(s) }()
	<-inAccept
	*e.polText = "fd20:0:ff:a::/64 127.0.1.99\n"
	if err := e.m.Reload(e.readPolicy, false); err != nil {
		t.Fatal(err)
	}
	close(proceed)
	<-fin
	if aborts.Load() != 1 || e.m.Stats().Accepted != 0 {
		t.Fatalf("aborts %d, %+v", aborts.Load(), e.m.Stats())
	}
	waitFor(t, "permits back", e.idle)
}

// A session kept by a reload counts against the rule its peer matches now, so
// narrowing or merging rules does not reset the per-rule limit.
func TestReloadMovesKeptSessionsToTheirNewRule(t *testing.T) {
	e := newEnv(t, admission.Limits{Pending: 8, Global: 8, PerRule: 1}, 2*time.Second)
	wide, narrow := netip.MustParsePrefix("fd20:0:ff:a::/64"), netip.MustParsePrefix("fd20:0:ff:a::/96")
	merged := netip.MustParsePrefix("fd20:0:ff::/48")
	s1 := e.syn(peerA)
	if d, _ := e.open(s1); d != "accept" {
		t.Fatal(d)
	}
	if d, _ := e.open(e.syn(netip.AddrPortFrom(peerA.Addr(), 40010))); d != "reject" {
		t.Fatalf("second session under PerRule=1: %s", d)
	}
	// Narrow the rule, same source: the session stays and moves to the /96.
	*e.polText = "fd20:0:ff:a::/96 127.0.1.17\nfd20:0:ff:b::/64 127.0.1.18\n"
	if err := e.m.Reload(e.readPolicy, false); err != nil {
		t.Fatal(err)
	}
	if st := e.m.Stats(); st.Open != 1 || st.ClosedByReload != 0 {
		t.Fatalf("%+v", st)
	}
	if e.lim.RuleCount(narrow) != 1 || e.lim.RuleCount(wide) != 0 {
		t.Fatalf("counts: narrow %d wide %d", e.lim.RuleCount(narrow), e.lim.RuleCount(wide))
	}
	if d, _ := e.open(e.syn(netip.AddrPortFrom(peerA.Addr(), 40011))); d != "reject" {
		t.Fatalf("narrowed rule let a second session in: %s", d)
	}
	// Merge A and B into one /48 with A's source: A's session moves there and
	// fills it, so B (now remapped and closed) cannot come back in.
	*e.polText = "fd20:0:ff::/48 127.0.1.17\n"
	if err := e.m.Reload(e.readPolicy, false); err != nil {
		t.Fatal(err)
	}
	if e.lim.RuleCount(merged) != 1 || e.lim.RuleCount(narrow) != 0 {
		t.Fatalf("counts: merged %d narrow %d", e.lim.RuleCount(merged), e.lim.RuleCount(narrow))
	}
	if d, _ := e.open(e.syn(peerB)); d != "reject" {
		t.Fatalf("merged rule over its limit: %s", d)
	}
	// Closing the session frees the merged rule.
	s1.peer.Close()
	waitFor(t, "session released", func() bool { return e.lim.RuleCount(merged) == 0 && e.m.Stats().Open == 0 })
	if d, _ := e.open(e.syn(peerB)); d != "accept" {
		t.Fatalf("after release: %s", d)
	}
}

// A handshake cannot complete while the caller is waiting in Drain to close
// the device. Model a SYN whose final ACK never arrives.
func TestDrainReturnsBeforeHandshakeCompletes(t *testing.T) {
	e := newEnv(t, admission.Limits{Pending: 1, Global: 1, PerRule: 1}, time.Second)
	s := e.syn(peerA)
	deviceClosed := make(chan struct{})
	s.accept = func() (net.Conn, error) {
		s.result <- "handshake"
		<-deviceClosed
		return nil, net.ErrClosed
	}
	decision, finished := e.open(s)
	if decision != "handshake" {
		t.Fatal(decision)
	}
	forced := make(chan int, 1)
	go func() { forced <- e.m.Drain(50 * time.Millisecond) }()
	select {
	case n := <-forced:
		if n != 1 {
			t.Errorf("forced %d sessions, want 1", n)
		}
	case <-time.After(time.Second):
		t.Error("drain waited for the unfinished handshake")
	}
	select {
	case <-e.m.Done():
		t.Error("manager went idle during a handshake")
	default:
	}
	close(deviceClosed)
	select {
	case <-e.m.Done():
	case <-time.After(time.Second):
		t.Fatal("manager did not go idle after the handshake ended")
	}
	<-finished
	if !e.idle() {
		t.Fatal("held a permit after shutdown")
	}
}

type failedHalfClose struct{ net.Conn }

func (failedHalfClose) CloseWrite() error { return errors.New("write shutdown failed") }

func TestHalfCloseFailureStopsReverseCopy(t *testing.T) {
	backend, server := net.Pipe()
	defer server.Close()
	tunnel, peer := net.Pipe()
	defer peer.Close()
	ss := &session{b: failedHalfClose{backend}, c: tunnel}
	defer ss.closeWith("cleanup", false)
	m := New(Options{})
	defer m.Close()
	done := make(chan struct{})
	go func() { m.relay(ss); close(done) }()
	// EOF toward the backend triggers CloseWrite. The backend will never
	// reply, so the reverse copy must be interrupted by the helper.
	peer.Close()
	select {
	case <-done:
		if why := ss.reason(); why != "half-close failed" {
			t.Fatalf("unexpected reason %q", why)
		}
	case <-time.After(time.Second):
		t.Fatal("reverse copy still waiting for a reply")
	}
}
