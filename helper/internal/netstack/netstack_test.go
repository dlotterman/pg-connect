//go:build harness

package netstack

import (
	"context"
	"io"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/tun"
)

// Two gVisor stacks wired back to back: srv is the helper side (SYN handler,
// no listener), cli dials it from a chosen source address.
func pairStacks(t testing.TB, srvAddr, cliAddr netip.Addr) (srv, cli *Net) {
	t.Helper()
	srv, cli, _ = pairStacksCut(t, srvAddr, cliAddr)
	return srv, cli
}

// pairStacksCut is pairStacks with a switch: once cut is set, every packet in
// either direction is dropped, as when the peer's tunnel vanishes.
func pairStacksCut(t testing.TB, srvAddr, cliAddr netip.Addr) (srv, cli *Net, cut *atomic.Bool) {
	t.Helper()
	cut = new(atomic.Bool)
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
	pump := func(from, to tun.Device) {
		bufs, sizes := [][]byte{make([]byte, 65535)}, make([]int, 1)
		for {
			n, err := from.Read(bufs, sizes, 0)
			if err != nil {
				return
			}
			if n > 0 && !cut.Load() {
				to.Write([][]byte{append([]byte(nil), bufs[0][:sizes[0]]...)}, 0)
			}
		}
	}
	go pump(sd, cd)
	go pump(cd, sd)
	t.Cleanup(func() { sd.Close(); cd.Close() })
	return srv, cli, cut
}

func TestSYNHandlerRejectIsRST(t *testing.T) {
	sa, ca := netip.MustParseAddr("fd00:0:1::1"), netip.MustParseAddr("fd20:0:ff:a::1")
	srv, cli := pairStacks(t, sa, ca)
	var seen atomic.Pointer[SYN]
	srv.SetSYNHandler(8, func(s *SYN) {
		seen.Store(s)
		s.Reject()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	t0 := time.Now()
	_, err := cli.DialContextTCPFrom(ctx, netip.AddrPortFrom(ca, 0), netip.AddrPortFrom(sa, 5432))
	if err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("dial: %v (want connection refused)", err)
	}
	if time.Since(t0) > time.Second {
		t.Fatalf("refusal took %v: not an immediate RST", time.Since(t0))
	}
	s := seen.Load()
	if s == nil || s.Local() != netip.AddrPortFrom(sa, 5432) || s.Remote().Addr() != ca {
		t.Fatalf("handler saw %+v", s)
	}
}

func TestSYNHandlerAcceptAndKeepalive(t *testing.T) {
	sa, ca := netip.MustParseAddr("fd00:0:1::1"), netip.MustParseAddr("fd20:0:ff:a::1")
	srv, cli := pairStacks(t, sa, ca)
	srv.SetSYNHandler(8, func(s *SYN) {
		c, err := s.Accept(Keepalive{Idle: 5 * time.Second, Interval: 5 * time.Second, Count: 3}, 0)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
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
	if _, err := io.ReadFull(c, buf); err != nil || string(buf) != "hello" {
		t.Fatalf("%q %v", buf, err)
	}
}

// A peer that vanishes (its packets stop, no FIN or RST) ends the accepted
// connection within about idle + count x interval, whether the connection was
// idle (keepalive) or the server was sending (user timeout). This is how the
// backend of a revoked client gets closed.
func TestVanishedPeerEndsConnection(t *testing.T) {
	const k = time.Second
	ka := Keepalive{Idle: k, Interval: k, Count: 3, UserTimeout: 4 * k}
	for _, busy := range []bool{false, true} {
		name := map[bool]string{false: "idle", true: "busy"}[busy]
		t.Run(name, func(t *testing.T) {
			sa, ca := netip.MustParseAddr("fd00:0:1::1"), netip.MustParseAddr("fd20:0:ff:a::1")
			srv, cli, cut := pairStacksCut(t, sa, ca)
			ended := make(chan time.Duration, 1)
			var cutAt atomic.Int64
			srv.SetSYNHandler(8, func(s *SYN) {
				c, err := s.Accept(ka, 0)
				if err != nil {
					t.Error(err)
					return
				}
				defer c.Close()
				if busy {
					buf := make([]byte, 16<<10)
					for {
						if _, err := c.Write(buf); err != nil {
							break
						}
					}
				} else {
					io.Copy(io.Discard, c)
				}
				ended <- time.Since(time.Unix(0, cutAt.Load()))
			})
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			c, err := cli.DialContextTCPFrom(ctx, netip.AddrPortFrom(ca, 0), netip.AddrPortFrom(sa, 5432))
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if busy {
				// Read a little so the server is mid-stream, then stop reading.
				if _, err := io.ReadFull(c, make([]byte, 64<<10)); err != nil {
					t.Fatal(err)
				}
			} else {
				time.Sleep(100 * time.Millisecond)
			}
			cutAt.Store(time.Now().UnixNano())
			cut.Store(true)
			select {
			case d := <-ended:
				t.Logf("server side ended %.1f s after the peer vanished", d.Seconds())
				if d < 2*k {
					t.Errorf("ended after %v, before any probe could have failed", d)
				}
			case <-time.After(15 * k):
				t.Fatal("server side still open 15 s after the peer vanished")
			}
		})
	}
}

// After SetAddresses the stack answers on the new address only; the handler
// (no listener to re-create) keeps working.
func TestAddressChangeKeepsHandler(t *testing.T) {
	a1, a2 := netip.MustParseAddr("fd00:0:1::1"), netip.MustParseAddr("fd00:0:2::1")
	ca := netip.MustParseAddr("fd20:0:ff:a::1")
	srv, cli := pairStacks(t, a1, ca)
	var accepted atomic.Int32
	srv.SetSYNHandler(8, func(s *SYN) {
		c, err := s.Accept(Keepalive{}, 0)
		if err != nil {
			return
		}
		accepted.Add(1)
		c.Close()
	})
	dial := func(a netip.Addr) error {
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		c, err := cli.DialContextTCPFrom(ctx, netip.AddrPortFrom(ca, 0), netip.AddrPortFrom(a, 5432))
		if err != nil {
			return err
		}
		defer c.Close()
		// The handler closes after it counts the connection, so waiting for
		// that close keeps the count below from racing the handler.
		_ = c.SetReadDeadline(time.Now().Add(1500 * time.Millisecond))
		_, _ = io.Copy(io.Discard, c)
		return nil
	}
	if err := dial(a1); err != nil {
		t.Fatal(err)
	}
	if err := srv.SetAddresses([]netip.Addr{a2}); err != nil {
		t.Fatal(err)
	}
	if err := dial(a2); err != nil {
		t.Fatalf("new address: %v", err)
	}
	if err := dial(a1); err == nil {
		t.Fatal("old address still answers")
	}
	if accepted.Load() != 2 {
		t.Fatalf("accepted %d", accepted.Load())
	}
	select {
	case <-srv.Done():
		t.Fatal("done closed early")
	default:
	}
	srv.Close()
	select {
	case <-srv.Done():
	default:
		t.Fatal("Done not closed by Close")
	}
	if err := srv.SetAddresses(nil); err == nil {
		t.Fatal("SetAddresses after Close should fail")
	}
}

// Abort resets: the peer's read fails with a reset, not EOF.
func TestAbortSendsRST(t *testing.T) {
	sa, ca := netip.MustParseAddr("fd00:0:1::1"), netip.MustParseAddr("fd20:0:ff:a::1")
	srv, cli := pairStacks(t, sa, ca)
	srv.SetSYNHandler(8, func(s *SYN) {
		c, err := s.Accept(Keepalive{}, 0)
		if err != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
		c.(*Conn).Abort()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := cli.DialContextTCPFrom(ctx, netip.AddrPortFrom(ca, 0), netip.AddrPortFrom(sa, 5432))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, err = c.Read(make([]byte, 1))
	if err == nil || err == io.EOF || !strings.Contains(err.Error(), "reset") {
		t.Fatalf("read after Abort: %v (want connection reset)", err)
	}
}

// Drop the SYN-ACK. Closing the server must wake the real TCP forwarder,
// even though the peer can never complete its handshake.
func TestCloseInterruptsHandshake(t *testing.T) {
	sa, ca := netip.MustParseAddr("fd00:0:1::1"), netip.MustParseAddr("fd20:0:ff:a::1")
	srv, cli, cut := pairStacksCut(t, sa, ca)
	accepted := make(chan error, 1)
	srv.SetSYNHandler(1, func(s *SYN) {
		cut.Store(true)
		c, err := s.Accept(Keepalive{}, 0)
		if c != nil {
			c.Close()
		}
		accepted <- err
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	go func() {
		c, err := cli.DialContextTCPFrom(ctx, netip.AddrPortFrom(ca, 0), netip.AddrPortFrom(sa, 5432))
		if err == nil {
			c.Close()
		}
	}()
	for (*netTun)(srv).stack.Stats().TCP.SegmentsSent.Value() == 0 {
		if ctx.Err() != nil {
			t.Fatal("server never sent a SYN-ACK")
		}
		time.Sleep(time.Millisecond)
	}
	srv.Close()
	select {
	case err := <-accepted:
		if err == nil {
			t.Fatal("accepted a connection without an ACK")
		}
	case <-time.After(time.Second):
		t.Fatal("device close did not interrupt the handshake")
	}
}
