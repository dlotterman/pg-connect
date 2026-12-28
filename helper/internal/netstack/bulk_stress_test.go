//go:build harness

package netstack

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime/pprof"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/tun"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
)

// TestBulkStress repeats the soak's bulk round between two stacks: a 66 MB
// download and a 33 MB upload, with small requests alongside and some packets
// dropped. A transfer that makes no progress for 30 s is a stall: the test
// writes a goroutine dump and fails. It runs only when asked:
//
//	PGC_STRESS_ROUNDS=200 PGC_STRESS_LOSS=0.001 PGC_STRESS_OUT=/tmp/out \
//	  go test -tags harness -modfile=go.harness.mod -run TestBulkStress ./internal/netstack
//
// PGC_STRESS_DEFAULT_BUFFERS=1 gives both stacks gVisor's default buffer range
// instead of the fixed 1 MiB, to compare. PGC_STRESS_PROBE=1 records each TCP
// endpoint's state after every segment and, on a stall, writes what both ends
// think (stall-NNN.txt). PGC_STRESS_CONTINUE=1 keeps going after a stall and
// fails at the end.
func TestBulkStress(t *testing.T) {
	rounds, _ := strconv.Atoi(os.Getenv("PGC_STRESS_ROUNDS"))
	if rounds == 0 {
		t.Skip("set PGC_STRESS_ROUNDS to run")
	}
	loss, _ := strconv.ParseFloat(os.Getenv("PGC_STRESS_LOSS"), 64)
	out := os.Getenv("PGC_STRESS_OUT")
	if out == "" {
		out = t.TempDir()
	}
	probe := os.Getenv("PGC_STRESS_PROBE") == "1"
	keepGoing := os.Getenv("PGC_STRESS_CONTINUE") == "1"
	if probe {
		installStallProbe()
		t.Cleanup(func() { tcpProtocol = tcp.NewProtocol })
	}
	sa, ca := netip.MustParseAddr("fd00:0:1::1"), netip.MustParseAddr("fd20:0:ff:c::1")
	srv, cli := pairStacksLossy(t, sa, ca, loss)
	stalls := 0
	onStall := func(what string, c net.Conn) func() {
		return func() {
			stalls++
			if probe {
				reportStall(out, stalls, what, c, srv, cli)
			}
		}
	}
	fail := func(what string) {
		if keepGoing {
			t.Logf("STALL %d: %s", stalls, what)
			return
		}
		stalled(t, out, what)
	}
	if os.Getenv("PGC_STRESS_DEFAULT_BUFFERS") == "1" {
		for _, n := range []*Net{srv, cli} {
			st := (*netTun)(n).stack
			snd := tcpip.TCPSendBufferSizeRangeOption{Min: 4096, Default: 1 << 20, Max: 4 << 20}
			rcv := tcpip.TCPReceiveBufferSizeRangeOption{Min: 4096, Default: 1 << 20, Max: 4 << 20}
			if err := st.SetTransportProtocolOption(tcp.ProtocolNumber, &snd); err != nil {
				t.Fatal(err)
			}
			if err := st.SetTransportProtocolOption(tcp.ProtocolNumber, &rcv); err != nil {
				t.Fatal(err)
			}
		}
	}
	down := bytes.Repeat([]byte("x"), 66107880)
	up := bytes.Repeat([]byte("y"), 33097177)
	// The helper's session settings: keepalive 5 s, three probes, user timeout 20 s.
	ka := Keepalive{Idle: 5 * time.Second, Interval: 5 * time.Second, Count: 3, UserTimeout: 20 * time.Second}
	srv.SetSYNHandler(64, func(s *SYN) {
		c, err := s.Accept(ka, 10*time.Second)
		if err != nil {
			return
		}
		go serve(c, down)
	})
	dial := func() net.Conn {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, err := cli.DialContextTCPFrom(ctx, netip.AddrPortFrom(ca, 0), netip.AddrPortFrom(sa, 5432))
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	// Small requests alongside, as the steady load runs beside the bulk phase.
	stop := make(chan struct{})
	var bg sync.WaitGroup
	for i := 0; i < 4; i++ {
		bg.Add(1)
		go func() {
			defer bg.Done()
			c := dial()
			defer c.Close()
			c.Write([]byte{'E'})
			buf := make([]byte, 512)
			for {
				select {
				case <-stop:
					return
				default:
				}
				c.SetDeadline(time.Now().Add(60 * time.Second))
				if _, err := c.Write(buf[:200]); err != nil {
					return
				}
				if _, err := io.ReadFull(c, buf[:200]); err != nil {
					return
				}
				time.Sleep(time.Duration(rand.IntN(20)) * time.Millisecond)
			}
		}()
	}
	defer func() { close(stop); bg.Wait() }()

	start := time.Now()
	for r := 1; r <= rounds; r++ {
		// Download: the server sends, then closes.
		c := dial()
		c.Write([]byte{'D'})
		n, err := copyWatched(io.Discard, c, c, onStall(fmt.Sprintf("round %d download", r), c))
		c.Close()
		if err != nil || n != int64(len(down)) {
			fail(fmt.Sprintf("round %d download: %d of %d bytes: %v", r, n, len(down), err))
		}
		// Upload: the client sends and half-closes; the server answers with its count.
		c = dial()
		c.Write([]byte{'U'})
		n, err = copyWatched(c, bytes.NewReader(up), c, onStall(fmt.Sprintf("round %d upload", r), c))
		if err == nil {
			err = c.(interface{ CloseWrite() error }).CloseWrite()
		}
		var reply [16]byte
		var m int
		if err == nil {
			c.SetReadDeadline(time.Now().Add(30 * time.Second))
			m, err = io.ReadFull(c, reply[:])
		}
		c.Close()
		if err != nil || string(reply[:m]) != fmt.Sprintf("%016d", len(up)) {
			fail(fmt.Sprintf("round %d upload: sent %d, reply %q: %v", r, n, reply[:m], err))
		}
		if r%25 == 0 {
			t.Logf("%d rounds in %s", r, time.Since(start).Round(time.Second))
		}
	}
	t.Logf("%d rounds in %s, loss %g, default buffers %q, stalls %d", rounds, time.Since(start).Round(time.Second), loss,
		os.Getenv("PGC_STRESS_DEFAULT_BUFFERS"), stalls)
	if stalls > 0 {
		t.Errorf("%d stalls", stalls)
	}
}

func serve(c net.Conn, down []byte) {
	defer c.Close()
	var mode [1]byte
	if _, err := io.ReadFull(c, mode[:]); err != nil {
		return
	}
	switch mode[0] {
	case 'D':
		copyWatched(c, bytes.NewReader(down), c, nil)
	case 'U':
		n, err := copyWatched(io.Discard, c, c, nil)
		if err == nil {
			c.Write([]byte(fmt.Sprintf("%016d", n)))
		}
	case 'E':
		io.Copy(c, c)
	}
}

// copyWatched copies like io.Copy, but gives up when 30 s pass without
// progress, calling onStall, if set, before it closes c. Without onStall (the
// server's side) it waits 75 s, so that the client's side reports first.
func copyWatched(dst io.Writer, src io.Reader, c net.Conn, onStall func()) (int64, error) {
	limit := 30 * time.Second
	if onStall == nil {
		limit = 75 * time.Second
	}
	var n atomic.Int64
	done := make(chan error, 1)
	go func() {
		_, err := io.CopyBuffer(writerFunc(func(p []byte) (int, error) {
			k, err := dst.Write(p)
			n.Add(int64(k))
			return k, err
		}), struct{ io.Reader }{src}, make([]byte, 32<<10))
		done <- err
	}()
	last, at := int64(-1), time.Now()
	for {
		select {
		case err := <-done:
			return n.Load(), err
		case <-time.After(time.Second):
			if v := n.Load(); v != last {
				last, at = v, time.Now()
			} else if time.Since(at) > limit {
				if onStall != nil {
					onStall()
				}
				c.Close()
				<-done
				return n.Load(), fmt.Errorf("no progress for 30 s")
			}
		}
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func stalled(t *testing.T, dir, what string) {
	t.Helper()
	f, err := os.Create(filepath.Join(dir, "goroutines.txt"))
	if err == nil {
		pprof.Lookup("goroutine").WriteTo(f, 2)
		f.Close()
	}
	t.Fatalf("%s (goroutines in %s)", what, dir)
}

// pairStacksLossy is pairStacks with each packet dropped with probability loss.
func pairStacksLossy(t testing.TB, srvAddr, cliAddr netip.Addr, loss float64) (srv, cli *Net) {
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
	pump := func(dir int, from, to tun.Device) {
		bufs, sizes := [][]byte{make([]byte, 65535)}, make([]int, 1)
		for {
			n, err := from.Read(bufs, sizes, 0)
			if err != nil {
				return
			}
			if n == 0 {
				continue
			}
			if !blackhole.Load() && (loss == 0 || rand.Float64() >= loss) {
				pumpPassed[dir].Add(1)
				to.Write([][]byte{append([]byte(nil), bufs[0][:sizes[0]]...)}, 0)
			} else {
				pumpDropped[dir].Add(1)
			}
		}
	}
	go pump(0, sd, cd)
	go pump(1, cd, sd)
	t.Cleanup(func() { sd.Close(); cd.Close() })
	return srv, cli
}
