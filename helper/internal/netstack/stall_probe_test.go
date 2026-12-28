//go:build harness

package netstack

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
)

// The stall probe keeps the last state gVisor reported for each TCP endpoint
// (after every segment it processes), so that a stalled transfer can be
// explained from both ends: what the sender thinks is in flight, what the
// receiver last acknowledged and advertised, and what the timers are set to.

type epKey struct {
	la, ra [16]byte
	lp, rp uint16
}

type probeRec struct {
	s  *tcp.TCPEndpointState // gVisor builds a new one for each call
	at time.Time
}

var probeStates sync.Map // epKey -> *probeRec

// blackhole makes the lossy pump drop everything (TestStallReport).
var blackhole atomic.Bool

// Packets the lossy pump passed and dropped, per direction.
var pumpPassed, pumpDropped [2]atomic.Int64 // 0: server to client, 1: client to server

func installStallProbe() {
	tcpProtocol = tcp.NewProtocolProbe(func(s *tcp.TCPEndpointState) {
		k := epKey{la: s.ID.LocalAddress.As16(), ra: s.ID.RemoteAddress.As16(), lp: s.ID.LocalPort, rp: s.ID.RemotePort}
		probeStates.Store(k, &probeRec{s: s, at: time.Now()})
	})
}

func keyOf(local, remote net.Addr) epKey {
	l, r := local.(*net.TCPAddr), remote.(*net.TCPAddr)
	var k epKey
	copy(k.la[:], l.IP.To16())
	copy(k.ra[:], r.IP.To16())
	k.lp, k.rp = uint16(l.Port), uint16(r.Port)
	return k
}

func reverse(k epKey) epKey { return epKey{la: k.ra, ra: k.la, lp: k.rp, rp: k.lp} }

// summary is the part of the state that says why bytes don't move.
func summary(b *strings.Builder, name string, k epKey) {
	v, ok := probeStates.Load(k)
	if !ok {
		fmt.Fprintf(b, "%s: no probe state\n", name)
		return
	}
	r := v.(*probeRec)
	s := r.s
	snd, rcv := &s.Sender, &s.Receiver
	fmt.Fprintf(b, "%s: last segment processed %s ago\n", name, time.Since(r.at).Round(time.Millisecond))
	fmt.Fprintf(b, "  snd: una=%d nxt=%d inflight=%d wnd=%d (scale %d) cwnd=%d ssthresh=%d outstanding=%d sackedOut=%d rto=%s srtt=%s closed=%v maxPayload=%d dupAcks=%d\n",
		snd.SndUna, snd.SndNxt, snd.SndUna.Size(snd.SndNxt), snd.SndWnd, snd.SndWndScale, snd.SndCwnd, snd.Ssthresh,
		snd.Outstanding, snd.SackedOut, snd.RTO, snd.RTTState.SRTT, snd.Closed, snd.MaxPayloadSize, snd.DupAckCount)
	fmt.Fprintf(b, "  snd recovery: %+v rack: %+v retransmitTS=%d spurious=%v\n", snd.FastRecovery, snd.RACKState, snd.RetransmitTS, snd.SpuriousRecovery)
	fmt.Fprintf(b, "  sndbuf: size=%d used=%d closed=%v mtu=%d ptb=%d\n",
		s.SndBufState.SndBufSize, s.SndBufState.SndBufUsed, s.SndBufState.SndClosed, s.SndBufState.SndMTU, s.SndBufState.PacketTooBigCount)
	fmt.Fprintf(b, "  rcv: nxt=%d acc=%d window=%d (scale %d) pendingBufUsed=%d rcvbuf used=%d closed=%v\n",
		rcv.RcvNxt, rcv.RcvAcc, rcv.RcvNxt.Size(rcv.RcvAcc), rcv.RcvWndScale, rcv.PendingBufUsed,
		s.RcvBufState.RcvBufUsed, s.RcvBufState.RcvClosed)
	fmt.Fprintf(b, "  sack: %+v\n", s.SACK)
}

func tcpStats(n *Net) map[string]uint64 {
	st := (*netTun)(n).stack.Stats().TCP
	out := map[string]uint64{}
	v := reflect.ValueOf(st)
	for i := 0; i < v.NumField(); i++ {
		if c, ok := v.Field(i).Interface().(*tcpip.StatCounter); ok && c != nil {
			out[v.Type().Field(i).Name] = c.Value()
		}
	}
	return out
}

func statDelta(b *strings.Builder, name string, a, z map[string]uint64) {
	fmt.Fprintf(b, "%s TCP counters that moved in 5 s:", name)
	moved := false
	for k, v := range z {
		if d := v - a[k]; d != 0 {
			fmt.Fprintf(b, " %s+%d", k, d)
			moved = true
		}
	}
	if !moved {
		b.WriteString(" none")
	}
	b.WriteString("\n")
}

// findEndpoint returns the stack's TCP endpoint for k, or nil.
// findEndpoint returns the endpoint, or locked true when some endpoint's
// lock could not be taken within 2 s.
func findEndpoint(n *Net, k epKey) (found *tcp.Endpoint, locked bool) {
	for _, te := range (*netTun)(n).stack.RegisteredEndpoints() {
		ep, ok := te.(*tcp.Endpoint)
		if !ok {
			continue
		}
		// Info locks the endpoint; don't let a stuck one hang the report.
		ch := make(chan stack.TransportEndpointID, 1)
		go func() { ch <- ep.Info().(*stack.TransportEndpointInfo).ID }()
		select {
		case id := <-ch:
			if id.LocalAddress.As16() == k.la && id.RemoteAddress.As16() == k.ra && id.LocalPort == k.lp && id.RemotePort == k.rp {
				return ep, false
			}
		case <-time.After(2 * time.Second):
			return nil, true
		}
	}
	return nil, false
}

// stuckGoroutines prints the goroutines waiting in gVisor's TCP or the link,
// shortened, so that a lock held for good shows who holds it.
func stuckGoroutines(b *strings.Builder) {
	buf := make([]byte, 8<<20)
	buf = buf[:runtime.Stack(buf, true)]
	for _, g := range strings.Split(string(buf), "\n\n") {
		if !strings.Contains(g, "gvisor.dev/gvisor/pkg/tcpip") {
			continue
		}
		head := strings.SplitN(g, "\n", 2)[0]
		if !strings.Contains(head, "semacquire") && !strings.Contains(head, "sync.") && !strings.Contains(head, "chan send") &&
			!strings.Contains(head, "running") && !strings.Contains(head, "runnable") && !strings.Contains(head, "select") {
			continue
		}
		lines := strings.Split(g, "\n")
		if len(lines) > 41 {
			lines = append(lines[:41], "\t...")
		}
		fmt.Fprintf(b, "goroutine dump: %s\n", strings.Join(lines, "\n  | "))
	}
}

// field follows unexported struct fields and pointers by name.
func field(v reflect.Value, path ...string) reflect.Value {
	for _, name := range path {
		for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
			if v.IsNil() {
				return reflect.Value{}
			}
			v = v.Elem()
		}
		if v.Kind() != reflect.Struct {
			return reflect.Value{}
		}
		v = v.FieldByName(name)
		if !v.IsValid() {
			return v
		}
	}
	return v
}

func show(v reflect.Value) string {
	if !v.IsValid() {
		return "?"
	}
	switch v.Kind() {
	case reflect.Bool:
		return fmt.Sprint(v.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return fmt.Sprint(v.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return fmt.Sprint(v.Uint())
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			return "nil"
		}
		return "set"
	}
	return v.Kind().String()
}

// timerState names gVisor's tcp timer states (timer.go): 0 uninitialized,
// 1 disabled, 2 enabled, 3 orphaned.
var timerState = map[string]string{"0": "uninit", "1": "disabled", "2": "enabled", "3": "orphaned"}

// senderInternals reads what the probe state lacks: the timers and the
// zero-window state of the sender. It reads without the endpoint's lock, so
// the values are a racy snapshot of an idle endpoint.
func senderInternals(b *strings.Builder, name string, n *Net, k epKey) {
	ep, locked := findEndpoint(n, k)
	if ep == nil && locked {
		fmt.Fprintf(b, "%s internals: an endpoint's lock is held for more than 2 s\n", name)
		stuckGoroutines(b)
		return
	}
	if ep == nil {
		fmt.Fprintf(b, "%s internals: endpoint not found\n", name)
		return
	}
	now := field(reflect.ValueOf((*netTun)(n).stack.Clock().NowMonotonic()), "nanoseconds").Int()
	snd := field(reflect.ValueOf(ep), "snd")
	fmt.Fprintf(b, "%s internals: state=%d", name, ep.State())
	for _, t := range []string{"resendTimer", "probeTimer", "reorderTimer", "corkTimer"} {
		tv := field(snd, t)
		st := show(field(tv, "state"))
		target := field(tv, "target", "nanoseconds")
		ct := field(tv, "clockTarget", "nanoseconds")
		rel := func(x reflect.Value) string {
			if !x.IsValid() || x.Int() == 0 {
				return "0"
			}
			return (time.Duration(x.Int() - now)).Round(time.Millisecond).String()
		}
		fmt.Fprintf(b, " %s=%s(target %s, clock %s, runtime %s)", t, timerState[st], rel(target), rel(ct), show(field(tv, "timer")))
	}
	fmt.Fprintf(b, " zeroWindowProbing=%s unackZWP=%s writeNext=%s cc=%s firstRtx=%s\n",
		show(field(snd, "zeroWindowProbing")), show(field(snd, "unackZeroWindowProbes")), show(field(snd, "writeNext")),
		show(field(snd, "state")), show(field(snd, "firstRetransmittedSegXmitTime", "nanoseconds")))
	wl := field(snd, "writeList", "writeList")
	fmt.Fprintf(b, "%s writeList: head=%s tail=%s\n", name, show(field(wl, "head")), show(field(wl, "tail")))
}

// reportStall writes what both ends of c think, then watches the packets and
// counters for 5 s more. It runs before c is closed.
func reportStall(dir string, seq int, what string, c net.Conn, srv, cli *Net) {
	var b strings.Builder
	fmt.Fprintf(&b, "stall %d at %s: %s\n", seq, time.Now().UTC().Format(time.RFC3339Nano), what)
	k := keyOf(c.LocalAddr(), c.RemoteAddr())
	summary(&b, "client end", k)
	summary(&b, "server end", reverse(k))
	senderInternals(&b, "client end", cli, k)
	senderInternals(&b, "server end", srv, reverse(k))
	p0 := [4]int64{pumpPassed[0].Load(), pumpDropped[0].Load(), pumpPassed[1].Load(), pumpDropped[1].Load()}
	s0, c0 := tcpStats(srv), tcpStats(cli)
	time.Sleep(5 * time.Second)
	p1 := [4]int64{pumpPassed[0].Load(), pumpDropped[0].Load(), pumpPassed[1].Load(), pumpDropped[1].Load()}
	fmt.Fprintf(&b, "packets in the next 5 s (all connections): server->client passed %d dropped %d, client->server passed %d dropped %d\n",
		p1[0]-p0[0], p1[1]-p0[1], p1[2]-p0[2], p1[3]-p0[3])
	statDelta(&b, "server", s0, tcpStats(srv))
	statDelta(&b, "client", c0, tcpStats(cli))
	b.WriteString("after 5 s:\n")
	summary(&b, "client end", k)
	summary(&b, "server end", reverse(k))
	senderInternals(&b, "client end", cli, k)
	senderInternals(&b, "server end", srv, reverse(k))
	for _, name := range []string{"client end", "server end"} {
		kk := k
		if name == "server end" {
			kk = reverse(k)
		}
		if v, ok := probeStates.Load(kk); ok {
			fmt.Fprintf(&b, "%s full state: %+v\n", name, v.(*probeRec).s)
		}
	}
	os.WriteFile(filepath.Join(dir, fmt.Sprintf("stall-%03d.txt", seq)), []byte(b.String()), 0o644)
	fmt.Print(b.String())
}

// TestStallReport checks the report on a transfer whose packets all vanish.
func TestStallReport(t *testing.T) {
	if raceEnabled {
		t.Skip("the probe reads endpoints without their locks")
	}
	installStallProbe()
	defer func() { tcpProtocol = tcp.NewProtocol; blackhole.Store(false) }()
	sa, ca := netip.MustParseAddr("fd00:0:1::1"), netip.MustParseAddr("fd20:0:ff:c::1")
	srv, cli := pairStacksLossy(t, sa, ca, 0)
	srv.SetSYNHandler(4, func(s *SYN) {
		c, err := s.Accept(Keepalive{}, 5*time.Second)
		if err == nil {
			go func() { io.Copy(c, bytes.NewReader(make([]byte, 64<<20))); c.Close() }()
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := cli.DialContextTCPFrom(ctx, netip.AddrPortFrom(ca, 0), netip.AddrPortFrom(sa, 5432))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	io.CopyN(io.Discard, c, 4<<20)
	blackhole.Store(true)
	time.Sleep(2 * time.Second)
	dir := t.TempDir()
	reportStall(dir, 1, "test", c, srv, cli)
	b, err := os.ReadFile(filepath.Join(dir, "stall-001.txt"))
	if err != nil || !bytes.Contains(b, []byte("snd: una=")) || !bytes.Contains(b, []byte("dropped")) {
		t.Fatalf("report: %v\n%s", err, b)
	}
}
