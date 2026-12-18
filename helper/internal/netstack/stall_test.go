//go:build harness

package netstack

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/tun"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// pairStacksStall wires two stacks like pairStacks. Once stall is set, nothing
// reads the server's device any more, as when connect-go's pump stops reading
// during a reconnect. Packets from the client still arrive.
func pairStacksStall(t testing.TB, srvAddr, cliAddr netip.Addr) (srv, cli *Net, stall *atomic.Bool) {
	t.Helper()
	stall = new(atomic.Bool)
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
	done := make(chan struct{})
	pump := func(from, to tun.Device, stops bool) {
		bufs, sizes := [][]byte{make([]byte, 65535)}, make([]int, 1)
		for {
			if stops && stall.Load() {
				select {
				case <-done:
					return
				case <-time.After(10 * time.Millisecond):
					continue
				}
			}
			n, err := from.Read(bufs, sizes, 0)
			if err != nil {
				return
			}
			if n > 0 {
				to.Write([][]byte{append([]byte(nil), bufs[0][:sizes[0]]...)}, 0)
			}
		}
	}
	go pump(sd, cd, true)
	go pump(cd, sd, false)
	t.Cleanup(func() { close(done); sd.Close(); cd.Close() })
	return srv, cli, stall
}

// A tunnel that stops reading must not freeze the stack. Before the device
// pulled its packets, the stack's own goroutines waited on the tunnel: Abort
// didn't return, and neither keepalive nor the user timeout ended a
// connection.
func TestStalledTunnelKeepsTimers(t *testing.T) {
	const k = time.Second
	ka := Keepalive{Idle: k, Interval: k, Count: 3, UserTimeout: 4 * k}
	for _, mode := range []string{"abort", "idle", "busy"} {
		t.Run(mode, func(t *testing.T) {
			sa, ca := netip.MustParseAddr("fd00:0:1::1"), netip.MustParseAddr("fd20:0:ff:a::1")
			srv, cli, stall := pairStacksStall(t, sa, ca)
			accepted := make(chan *Conn, 1)
			ended := make(chan time.Duration, 1)
			var stalledAt atomic.Int64
			srv.SetSYNHandler(8, func(s *SYN) {
				c, err := s.Accept(ka, 0)
				if err != nil {
					t.Error(err)
					return
				}
				accepted <- c.(*Conn)
				switch mode {
				case "idle":
					io.Copy(io.Discard, c)
				case "busy", "abort":
					buf := make([]byte, 16<<10)
					for {
						if _, err := c.Write(buf); err != nil {
							break
						}
					}
				}
				ended <- time.Since(time.Unix(0, stalledAt.Load()))
			})
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			c, err := cli.DialContextTCPFrom(ctx, netip.AddrPortFrom(ca, 0), netip.AddrPortFrom(sa, 5432))
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			sc := <-accepted
			if mode != "idle" {
				// Let the transfer get going and fill the queue.
				go io.Copy(io.Discard, c)
				time.Sleep(200 * time.Millisecond)
			}
			stalledAt.Store(time.Now().UnixNano())
			stall.Store(true)
			if mode == "abort" {
				time.Sleep(200 * time.Millisecond)
				returned := make(chan struct{})
				go func() { sc.Abort(); close(returned) }()
				select {
				case <-returned:
				case <-time.After(2 * time.Second):
					t.Fatal("Abort didn't return while the tunnel was stalled")
				}
				return
			}
			select {
			case d := <-ended:
				// Keepalive: idle + count x interval = 4 s. User timeout: 4 s.
				if d > 8*k {
					t.Fatalf("%s connection ended %v after the stall; want about 4 s", mode, d)
				}
				t.Logf("%s connection ended %v after the stall", mode, d)
			case <-time.After(12 * k):
				t.Fatalf("%s connection still open 12 s after the tunnel stalled", mode)
			}
		})
	}
}

// A peer that sends one SYN and goes silent must not hold the handler: Accept
// gives up after the handshake bound. gVisor alone would retry the SYN-ACK
// for about two minutes.
func TestHandshakeTimeout(t *testing.T) {
	sa, ca := netip.MustParseAddr("fd00:0:1::1"), netip.MustParseAddr("fd20:0:ff:a::1")
	srv, cli, cut := pairStacksCut(t, sa, ca)
	result := make(chan error, 1)
	took := make(chan time.Duration, 1)
	srv.SetSYNHandler(8, func(s *SYN) {
		cut.Store(true) // the SYN arrived; the SYN-ACK and everything after are lost
		t0 := time.Now()
		_, err := s.Accept(Keepalive{}, 500*time.Millisecond)
		took <- time.Since(t0)
		result <- err
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go cli.DialContextTCPFrom(ctx, netip.AddrPortFrom(ca, 0), netip.AddrPortFrom(sa, 5432))
	select {
	case err := <-result:
		d := <-took
		if !errors.Is(err, ErrHandshakeTimeout) {
			t.Fatalf("Accept: %v, want ErrHandshakeTimeout", err)
		}
		if d < 400*time.Millisecond || d > 2*time.Second {
			t.Fatalf("Accept gave up after %v, want about 0.5 s", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Accept still waiting 5 s after the SYN; the handshake has no bound")
	}
}

// A handshake that completes within the bound is unaffected by it.
func TestHandshakeBoundAllowsNormalAccept(t *testing.T) {
	sa, ca := netip.MustParseAddr("fd00:0:1::1"), netip.MustParseAddr("fd20:0:ff:a::1")
	srv, cli := pairStacks(t, sa, ca)
	srv.SetSYNHandler(8, func(s *SYN) {
		c, err := s.Accept(Keepalive{}, 200*time.Millisecond)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		time.Sleep(500 * time.Millisecond) // past the bound: the timer must not touch an open connection
		io.Copy(c, c)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := cli.DialContextTCPFrom(ctx, netip.AddrPortFrom(ca, 0), netip.AddrPortFrom(sa, 5432))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Write([]byte("hello"))
	buf := make([]byte, 5)
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "hello" {
		t.Fatalf("%q %v", buf, err)
	}
}

// ReadContext returns the context's error without taking a packet, and Close
// ends a waiting Read.
func TestReadContextEnds(t *testing.T) {
	d, _, err := CreateNetTUN([]netip.Addr{netip.MustParseAddr("fd00:0:1::1")}, 1280)
	if err != nil {
		t.Fatal(err)
	}
	dev := d.(*netTun)
	bufs, sizes := [][]byte{make([]byte, 1500)}, make([]int, 1)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	if _, err := dev.ReadContext(ctx, bufs, sizes, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("ReadContext after cancel: %v", err)
	}
	read := make(chan error, 1)
	go func() { _, err := dev.Read(bufs, sizes, 0); read <- err }()
	time.Sleep(50 * time.Millisecond)
	d.Close()
	select {
	case err := <-read:
		if !errors.Is(err, os.ErrClosed) {
			t.Fatalf("Read after Close: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Read still waiting after Close")
	}
}

// A read whose ctx has already ended must leave queued packets for the next
// run. gVisor's queue picks at random between a ready packet and a done ctx.
func TestCanceledReadLeavesPackets(t *testing.T) {
	d, _, err := CreateNetTUN([]netip.Addr{netip.MustParseAddr("fd00:0:1::1")}, 1280)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	dev := d.(*netTun)
	const n = 100
	for i := 0; i < n; i++ {
		pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{
			Payload: buffer.MakeWithData([]byte{0x60, byte(i)}),
		})
		var l stack.PacketBufferList
		l.PushBack(pkt)
		if w, terr := dev.ep.WritePackets(l); w != 1 {
			t.Fatalf("queue packet %d: %v", i, terr)
		}
		pkt.DecRef()
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	bufs, sizes := [][]byte{make([]byte, 1500)}, make([]int, 1)
	for i := 0; i < n; i++ {
		if _, err := dev.ReadContext(ctx, bufs, sizes, 0); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled read %d: %v", i, err)
		}
	}
	if q := dev.ep.NumQueued(); q != n {
		t.Fatalf("canceled reads took %d of %d packets", n-q, n)
	}
}
