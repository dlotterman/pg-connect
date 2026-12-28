package netstack

import (
	"errors"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/waiter"
)

// SYN is one incoming TCP connection request, seen before any endpoint
// exists. Exactly one of Reject or Accept must be called, once.
//
// The stack's forwarder hands every SYN that no endpoint claims to the
// handler, whatever its destination address and port, so the handler (not a
// listener) decides what is served. Calling neither would leak the request;
// the forwarder's in-flight limit then drops later SYNs.
type SYN struct {
	r             *tcp.ForwarderRequest
	local, remote netip.AddrPort
}

func (s *SYN) Local() netip.AddrPort  { return s.local }
func (s *SYN) Remote() netip.AddrPort { return s.remote }

// Reject answers the SYN with an RST and allocates no socket.
func (s *SYN) Reject() { s.r.Complete(true) }

// Keepalive is the TCP keepalive applied to an accepted connection.
// UserTimeout, when set, also ends a connection that retransmits while the
// peer stays silent that long, which keepalive alone does not cover: probes
// only run on an idle connection, so a backend streaming rows to a peer that
// vanished would otherwise wait out the full retransmission backoff. See
// watchPeer for why this isn't gVisor's TCP_USER_TIMEOUT.
type Keepalive struct {
	Idle, Interval time.Duration
	Count          int
	UserTimeout    time.Duration
}

// Conn is an accepted connection. Close ends it with a FIN, after queued
// data; Abort ends it at once with an RST.
type Conn struct {
	*gonet.TCPConn
	ep       tcpip.Endpoint
	done     chan struct{} // closed by Close and Abort; ends watchPeer
	doneOnce sync.Once
}

// Abort resets the connection (SO_LINGER with a zero timeout, then close), so
// the peer learns at once that the session was revoked instead of waiting for
// a FIN that may sit behind queued data or a dead tunnel.
func (c *Conn) Abort() {
	c.stopWatch()
	c.ep.SocketOptions().SetLinger(tcpip.LingerOption{Enabled: true, Timeout: 0})
	_ = c.TCPConn.Close()
}

// Close ends the connection with a FIN, after queued data.
func (c *Conn) Close() error {
	c.stopWatch()
	return c.TCPConn.Close()
}

func (c *Conn) stopWatch() { c.doneOnce.Do(func() { close(c.done) }) }

// watchPeer resets the connection when ut has passed since its first
// retransmission timeout after the peer was last heard, and the peer has sent
// nothing since: the TCP user timeout, as Linux applies it, to within ut/8.
// gVisor's own TCP_USER_TIMEOUT counts from the first retransmission since all
// sent data was last acknowledged. A long transfer may never get there, so a
// timeout minutes later ended a healthy session at once, with no RST
// (TestUserTimeoutAfterRecovery).
func (c *Conn) watchPeer(ut time.Duration) {
	st, ok := c.ep.Stats().(*tcp.Stats)
	if !ok {
		o := tcpip.TCPUserTimeoutOption(ut)
		_ = c.ep.SetSockOpt(&o)
		return
	}
	tick := max(ut/8, 10*time.Millisecond)
	go func() {
		t := time.NewTicker(tick)
		defer t.Stop()
		heard, timeouts := st.SegmentsReceived.Value(), st.SendErrors.Timeouts.Value()
		var since time.Time // the first timeout seen since the peer was last heard
		for {
			select {
			case <-c.done:
				return
			case <-t.C:
			}
			if n := st.SegmentsReceived.Value(); n != heard {
				heard, timeouts, since = n, st.SendErrors.Timeouts.Value(), time.Time{}
				continue
			}
			if st.SendErrors.Timeouts.Value() == timeouts {
				continue
			}
			if since.IsZero() {
				since = time.Now()
			} else if time.Since(since) >= ut {
				c.Abort()
				return
			}
		}
	}()
}

// ErrNoBuffers is returned by Accept when the stack is out of buffer space,
// the gVisor counterpart of ENOBUFS.
var ErrNoBuffers = errors.New("netstack: no buffer space")

// ErrHandshakeTimeout is returned by Accept when the peer didn't complete the
// handshake in time.
var ErrHandshakeTimeout = errors.New("netstack: handshake timeout")

// handshakeRetry is how often Accept wakes a handshake that ran out of time,
// in case the first wake came before gVisor started waiting.
const handshakeRetry = 100 * time.Millisecond

// Accept completes the handshake and returns the connection. A failure also
// answers with an RST. The keepalive probes start after Idle.
//
// A positive handshake bounds the wait for the peer's ACK. gVisor's forwarder
// waits for it without a deadline and ignores TCPSynRetriesOption, so a peer
// that sends one SYN and goes silent would otherwise hold the caller, and the
// backend connection it dialed, for about two minutes of SYN-ACK retries.
func (s *SYN) Accept(ka Keepalive, handshake time.Duration) (net.Conn, error) {
	var wq waiter.Queue
	var timedOut atomic.Bool
	if handshake > 0 {
		// gVisor waits for a writable event on wq, then checks whether the
		// endpoint is connected; if not, it closes it, which resets the peer.
		// This relies on gVisor internals, not its API: in the pinned
		// version, ForwarderRequest.CreateEndpoint calls performHandshake,
		// which waits on wq and rechecks the state on each wake. Check that
		// path on every gVisor upgrade; TestHandshakeTimeout fails if it
		// changes.
		finished := make(chan struct{})
		defer close(finished)
		go func() {
			t := time.NewTimer(handshake)
			defer t.Stop()
			select {
			case <-finished:
				return
			case <-t.C:
			}
			timedOut.Store(true)
			tick := time.NewTicker(handshakeRetry)
			defer tick.Stop()
			for {
				wq.Notify(waiter.WritableEvents)
				select {
				case <-finished:
					return
				case <-tick.C:
				}
			}
		}()
	}
	ep, terr := s.r.CreateEndpoint(&wq)
	if terr != nil {
		s.r.Complete(true)
		if _, ok := terr.(*tcpip.ErrNoBufferSpace); ok {
			return nil, ErrNoBuffers
		}
		if timedOut.Load() {
			return nil, ErrHandshakeTimeout
		}
		return nil, errors.New("netstack: CreateEndpoint: " + terr.String())
	}
	s.r.Complete(false)
	if ka.Idle > 0 {
		ep.SocketOptions().SetKeepAlive(true)
		idle := tcpip.KeepaliveIdleOption(ka.Idle)
		_ = ep.SetSockOpt(&idle)
		iv := ka.Interval
		if iv <= 0 {
			iv = ka.Idle
		}
		interval := tcpip.KeepaliveIntervalOption(iv)
		_ = ep.SetSockOpt(&interval)
		if ka.Count > 0 {
			_ = ep.SetSockOptInt(tcpip.KeepaliveCountOption, ka.Count)
		}
	}
	c := &Conn{TCPConn: gonet.NewTCPConn(&wq, ep), ep: ep, done: make(chan struct{})}
	if ka.UserTimeout > 0 {
		c.watchPeer(ka.UserTimeout)
	}
	return c, nil
}

// SetSYNHandler makes h receive every TCP connection request that reaches
// the stack, each on its own goroutine, with at most maxInFlight requests
// unanswered at once (the forwarder silently drops SYNs beyond that; the
// peer retransmits). The handler may block, for example to dial a backend,
// before it accepts or rejects. Non-SYN segments for unknown connections
// still get the stack's own RST.
func (n *Net) SetSYNHandler(maxInFlight int, h func(*SYN)) {
	tun := (*netTun)(n)
	f := tcp.NewForwarder(tun.stack, 0, maxInFlight, func(r *tcp.ForwarderRequest) {
		id := r.ID()
		local, _ := netip.AddrFromSlice(id.LocalAddress.AsSlice())
		remote, _ := netip.AddrFromSlice(id.RemoteAddress.AsSlice())
		h(&SYN{r: r,
			local:  netip.AddrPortFrom(local.Unmap(), id.LocalPort),
			remote: netip.AddrPortFrom(remote.Unmap(), id.RemotePort)})
	})
	tun.stack.SetTransportProtocolHandler(tcp.ProtocolNumber, f.HandlePacket)
}
