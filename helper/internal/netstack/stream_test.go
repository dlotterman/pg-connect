//go:build harness

package netstack

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"net/netip"
	"testing"
	"time"
)

// Each iteration includes one connection, both userspace TCP stacks and
// the in-memory packet pump. Check the payload even when measuring speed.
func BenchmarkTCPStream(b *testing.B) {
	sa := netip.MustParseAddr("fd00:0:1::1")
	ca := netip.MustParseAddr("fd20:0:ff:a::1")
	srv, cli := pairStacks(b, sa, ca)
	payload := bytes.Repeat([]byte("0123456789abcdef"), 512*1024)
	want := sha256.Sum256(payload)
	sent := make(chan error, 1)
	srv.SetSYNHandler(8, func(s *SYN) {
		c, err := s.Accept(Keepalive{}, 0)
		if err == nil {
			defer c.Close()
			c.SetWriteDeadline(time.Now().Add(30 * time.Second))
			_, err = io.Copy(c, bytes.NewReader(payload))
		}
		sent <- err
	})
	b.ReportAllocs()
	b.SetBytes(int64(len(payload)))
	for b.Loop() {
		ctx, cancel := context.WithTimeout(b.Context(), 5*time.Second)
		c, err := cli.DialContextTCPFrom(ctx, netip.AddrPortFrom(ca, 0), netip.AddrPortFrom(sa, 5432))
		cancel()
		if err != nil {
			b.Fatal(err)
		}
		c.SetReadDeadline(time.Now().Add(30 * time.Second))
		got := sha256.New()
		n, err := io.Copy(got, c)
		c.Close()
		if err != nil {
			b.Fatal(err)
		}
		if err := <-sent; err != nil {
			b.Fatal(err)
		}
		if n != int64(len(payload)) || !bytes.Equal(got.Sum(nil), want[:]) {
			b.Fatalf("stream mismatch after %d bytes", n)
		}
	}
}
