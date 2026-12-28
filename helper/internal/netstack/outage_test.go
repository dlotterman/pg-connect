//go:build harness

package netstack

import (
	"io"
	"net"
	"net/netip"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/tun"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
)

// TestOutageRecovery checks how a bulk transfer recovers from a short outage
// that loses a whole window, as a tunnel's reconnect does. It should recover
// in slow start within a few round trips, as Linux does.
//
// With RACK loss detection (gVisor's default; PGC_RACK=1 here), gVisor from
// May 2025 and from December 28, 2026 enter SACK recovery from RACK after the
// timeout and resend about two segments per timeout, and the session's 20 s
// user timeout ends the connection first. CreateNetTUN turns RACK off.
func TestOutageRecovery(t *testing.T) {
	b := newBulk(t, 20*time.Second) // the helper's session setting
	b.recover("before")
	b.outage()
	r := b.recover("after a 300 ms outage")
	t.Logf("1 MB after a 300 ms outage took %s", r.Round(time.Millisecond))
	if r > 2*time.Second {
		t.Errorf("1 MB took %s after a 300 ms outage", r.Round(time.Millisecond))
	}
}

// TestUserTimeoutAfterRecovery checks that a session survives two short
// outages further apart than its user timeout, over a link with a 40 ms round
// trip so that data is in flight all along. gVisor measures TCP_USER_TIMEOUT
// from the first retransmission, and clears that only when every byte sent has
// been acknowledged; Linux clears it once no retransmission is outstanding.
// Without RACK, the sender resends from the head of its queue after the
// timeout, the ACK for that covers everything sent, and the baseline clears.
func TestUserTimeoutAfterRecovery(t *testing.T) {
	const uto = 3 * time.Second
	b := newBulkDelay(t, uto, 20*time.Millisecond)
	b.recover("before")
	b.outage() // the first retransmission timeout sets gVisor's baseline
	b.recover("after the first outage")
	for end := time.Now().Add(uto + time.Second); time.Now().Before(end); {
		b.recover("between the outages")
	}
	b.outage()
	b.recover("after the second outage")
}

type bulk struct {
	t    *testing.T
	got  atomic.Int64
	werr chan error
}

// newBulk starts a transfer that never ends, from a server whose sessions have
// the given user timeout to a client that reads as fast as it can.
func newBulk(t *testing.T, uto time.Duration) *bulk { return newBulkDelay(t, uto, 0) }

// newBulkDelay is newBulk over a link that delays each packet, so that data is
// in flight all the time, as on a real path.
func newBulkDelay(t *testing.T, uto, delay time.Duration) *bulk {
	t.Cleanup(func() { blackhole.Store(false) })
	sa, ca := netip.MustParseAddr("fd00:0:1::1"), netip.MustParseAddr("fd20:0:ff:c::1")
	var srv, cli *Net
	if delay == 0 {
		srv, cli = pairStacksLossy(t, sa, ca, 0)
	} else {
		srv, cli = pairStacksDelay(t, sa, ca, delay)
	}
	if os.Getenv("PGC_RACK") == "1" {
		for _, n := range []*Net{srv, cli} {
			opt := tcpip.TCPRecovery(tcpip.TCPRACKLossDetection)
			if err := (*netTun)(n).stack.SetTransportProtocolOption(tcp.ProtocolNumber, &opt); err != nil {
				t.Fatal(err)
			}
		}
	}
	b := &bulk{t: t, werr: make(chan error, 1)}
	srv.SetSYNHandler(4, func(s *SYN) {
		c, err := s.Accept(Keepalive{UserTimeout: uto}, 5*time.Second)
		if err != nil {
			b.werr <- err
			return
		}
		go func() {
			defer c.Close()
			buf := make([]byte, 64<<10)
			for {
				if _, err := c.Write(buf); err != nil {
					b.werr <- err
					return
				}
			}
		}()
	})
	c, err := cli.DialContextTCPFrom(t.Context(), netip.AddrPortFrom(ca, 0), netip.AddrPortFrom(sa, 5432))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	go io.Copy(io.Discard, readCounter{c, &b.got})
	return b
}

// outage drops every packet both ways for 300 ms: past the 200 ms minimum
// retransmission timeout, and well under any user timeout here.
func (b *bulk) outage() {
	blackhole.Store(true)
	time.Sleep(300 * time.Millisecond)
	blackhole.Store(false)
}

// recover waits until 1 MB more has arrived, and returns how long it took.
func (b *bulk) recover(what string) time.Duration {
	b.t.Helper()
	start, before := time.Now(), b.got.Load()
	for b.got.Load()-before < 1<<20 {
		select {
		case err := <-b.werr:
			b.t.Fatalf("%s: the sender gave up after %s: %v", what, time.Since(start).Round(time.Millisecond), err)
		default:
		}
		if time.Since(start) > 30*time.Second {
			b.t.Fatalf("%s: 1 MB took more than 30 s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return time.Since(start)
}

type readCounter struct {
	net.Conn
	n *atomic.Int64
}

func (r readCounter) Read(p []byte) (int, error) {
	n, err := r.Conn.Read(p)
	r.n.Add(int64(n))
	return n, err
}

// pairStacksDelay wires two stacks through a link that delays every packet by
// d, in order, and drops them while blackhole is set.
func pairStacksDelay(t testing.TB, srvAddr, cliAddr netip.Addr, d time.Duration) (srv, cli *Net) {
	t.Helper()
	sd, srv, err := CreateNetTUN(nil, 1280)
	if err != nil {
		t.Fatal(err)
	}
	cd, cli, err := CreateNetTUN([]netip.Addr{cliAddr}, 1280)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.SetAddresses([]netip.Addr{srvAddr}); err != nil {
		t.Fatal(err)
	}
	type delayed struct {
		at  time.Time
		pkt []byte
	}
	pump := func(from, to tun.Device) {
		q := make(chan delayed, 1<<16)
		go func() {
			for p := range q {
				time.Sleep(time.Until(p.at))
				to.Write([][]byte{p.pkt}, 0)
			}
		}()
		bufs, sizes := [][]byte{make([]byte, 65535)}, make([]int, 1)
		for {
			n, err := from.Read(bufs, sizes, 0)
			if err != nil {
				close(q)
				return
			}
			if n == 0 || blackhole.Load() {
				continue
			}
			select {
			case q <- delayed{time.Now().Add(d), append([]byte(nil), bufs[0][:sizes[0]]...)}:
			default: // a full link drops, as a router would
			}
		}
	}
	go pump(sd, cd)
	go pump(cd, sd)
	t.Cleanup(func() { sd.Close(); cd.Close() })
	return srv, cli
}
