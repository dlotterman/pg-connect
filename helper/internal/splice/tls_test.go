package splice

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"pg-connect/helper/internal/admission"
)

// fakePG answers an SSLRequest with reply, then records everything else it gets
// and echoes it. Anything that isn't an SSLRequest is recorded and echoed from the
// first byte.
type fakePG struct {
	reply byte
	got   chan []byte // what the backend received, per connection, at EOF
}

func (f *fakePG) serve(t *testing.T, c net.Conn) {
	defer c.Close()
	var all bytes.Buffer
	head := make([]byte, 8)
	n, _ := io.ReadFull(c, head)
	all.Write(head[:n])
	if n == 8 && binary.BigEndian.Uint32(head[4:]) == sslRequest {
		c.Write([]byte{f.reply})
	} else {
		c.Write(head[:n])
	}
	rest, _ := io.ReadAll(io.TeeReader(c, c))
	all.Write(rest)
	f.got <- all.Bytes()
}

// tlsEnv is an env whose backend is a fakePG, with the TLS check on.
func tlsEnv(t *testing.T, reply byte) (*env, *fakePG) {
	e := newEnv(t, admission.Limits{Pending: 4, Global: 4, PerRule: 4}, time.Second)
	pg := &fakePG{reply: reply, got: make(chan []byte, 4)}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go pg.serve(t, c)
		}
	}()
	e.m.dial = func(ctx context.Context, _ netip.Addr, _ netip.AddrPort) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", l.Addr().String())
	}
	e.m.SetRequireTLS(true)
	return e, pg
}

func request(code uint32) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint32(b, 8)
	binary.BigEndian.PutUint32(b[4:], code)
	return b
}

// startup is a protocol 3.0 startup message, as a client without TLS sends first.
func startup() []byte {
	body := append(binary.BigEndian.AppendUint32(nil, 3<<16), "user\x00alice\x00\x00"...)
	return append(binary.BigEndian.AppendUint32(nil, uint32(len(body)+4)), body...)
}

func readN(t *testing.T, c net.Conn, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(c, b); err != nil {
		t.Fatalf("read %d bytes: %v", n, err)
	}
	return b
}

func finish(t *testing.T, s *fakeSYN, fin chan struct{}) {
	t.Helper()
	s.peer.(*net.TCPConn).CloseWrite()
	select {
	case <-fin:
	case <-time.After(5 * time.Second):
		t.Fatal("session did not end")
	}
}

func backendGot(t *testing.T, pg *fakePG) []byte {
	t.Helper()
	select {
	case b := <-pg.got:
		return b
	case <-time.After(5 * time.Second):
		t.Fatal("the backend saw no session")
		return nil
	}
}

func TestTLSRequestAccepted(t *testing.T) {
	e, pg := tlsEnv(t, 'S')
	s := e.syn(peerA)
	if d, fin := e.open(s); d != "accept" {
		t.Fatal(d)
	} else {
		s.peer.Write(request(sslRequest))
		if r := readN(t, s.peer, 1); r[0] != 'S' {
			t.Fatalf("reply %q", r)
		}
		// The relay starts at the next byte: the TLS handshake.
		s.peer.Write([]byte{tlsHandshake, 3, 1})
		if r := readN(t, s.peer, 3); !bytes.Equal(r, []byte{tlsHandshake, 3, 1}) {
			t.Fatalf("relayed %x", r)
		}
		finish(t, s, fin)
	}
	if got := backendGot(t, pg); !bytes.Equal(got, append(request(sslRequest), tlsHandshake, 3, 1)) {
		t.Fatalf("backend got %x", got)
	}
	if st := e.m.Stats(); st.Accepted != 1 || st.RefusedNoTLS != 0 || st.BytesToBackend != 11 || st.BytesToPeer != 4 {
		t.Fatalf("%+v", st)
	}
}

func TestTLSDirect(t *testing.T) {
	e, pg := tlsEnv(t, 'S')
	s := e.syn(peerA)
	_, fin := e.open(s)
	hello := []byte{tlsHandshake, 3, 1, 0, 5, 1, 2, 3, 4, 5}
	s.peer.Write(hello)
	if r := readN(t, s.peer, len(hello)); !bytes.Equal(r, hello) {
		t.Fatalf("echo %x", r)
	}
	finish(t, s, fin)
	if got := backendGot(t, pg); !bytes.Equal(got, hello) {
		t.Fatalf("backend got %x", got)
	}
}

// A client that has a GSSAPI credential asks for GSSAPI encryption first. The
// helper declines, and the client asks for TLS next.
func TestTLSAfterDeclinedGSS(t *testing.T) {
	e, pg := tlsEnv(t, 'S')
	s := e.syn(peerA)
	_, fin := e.open(s)
	s.peer.Write(request(gssEncRequest))
	if r := readN(t, s.peer, 1); r[0] != 'N' {
		t.Fatalf("GSS reply %q", r)
	}
	s.peer.Write(request(sslRequest))
	if r := readN(t, s.peer, 1); r[0] != 'S' {
		t.Fatalf("SSL reply %q", r)
	}
	finish(t, s, fin)
	if got := backendGot(t, pg); !bytes.Equal(got, request(sslRequest)) {
		t.Fatalf("the backend got %x; a GSSENCRequest must not reach it", got)
	}
}

func TestTLSCancelPasses(t *testing.T) {
	e, pg := tlsEnv(t, 'S')
	s := e.syn(peerA)
	_, fin := e.open(s)
	cancel := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, 16), cancelRequest)
	cancel = append(cancel, 0, 0, 0, 42, 1, 2, 3, 4)
	s.peer.Write(cancel)
	readN(t, s.peer, 8) // the fake echoes the first 8 bytes
	finish(t, s, fin)
	if got := backendGot(t, pg); !bytes.Equal(got, cancel) {
		t.Fatalf("backend got %x", got)
	}
}

// expectRefusal reads the ErrorResponse and then EOF: the peer's message was read,
// so the close is graceful and the error isn't lost to a reset.
func expectRefusal(t *testing.T, c net.Conn, want string) {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	b, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("read: %v (got %q)", err, b)
	}
	if len(b) < 5 || b[0] != 'E' || int(binary.BigEndian.Uint32(b[1:5])) != len(b)-1 {
		t.Fatalf("not one ErrorResponse: %q", b)
	}
	for _, f := range []string{"SFATAL\x00", "C28000\x00", "M" + want} {
		if !strings.Contains(string(b), f) {
			t.Fatalf("ErrorResponse lacks %q: %q", f, b)
		}
	}
}

func TestTLSRefusesClearText(t *testing.T) {
	e, pg := tlsEnv(t, 'S')
	s := e.syn(peerA)
	_, fin := e.open(s)
	s.peer.Write(startup())
	expectRefusal(t, s.peer, "pg-connect accepts only encrypted connections. Connect with sslmode=require")
	<-fin
	if got := backendGot(t, pg); len(got) != 0 {
		t.Fatalf("the backend got %x", got)
	}
	if st := e.m.Stats(); st.RefusedNoTLS != 1 || st.Accepted != 0 || st.Open != 0 {
		t.Fatalf("%+v", st)
	}
	if !e.idle() {
		t.Fatal("permits leaked")
	}
}

func TestTLSRefusesSecondGSSRequest(t *testing.T) {
	e, _ := tlsEnv(t, 'S')
	s := e.syn(peerA)
	_, fin := e.open(s)
	s.peer.Write(request(gssEncRequest))
	readN(t, s.peer, 1)
	s.peer.Write(request(gssEncRequest))
	expectRefusal(t, s.peer, "pg-connect accepts only encrypted connections.")
	<-fin
}

// A server without TLS answers 'N'. A client with sslmode=prefer then sends a
// startup message, and gets an error instead of a session in clear text.
func TestTLSServerWithoutTLS(t *testing.T) {
	e, pg := tlsEnv(t, 'N')
	s := e.syn(peerA)
	_, fin := e.open(s)
	s.peer.Write(request(sslRequest))
	if r := readN(t, s.peer, 1); r[0] != 'N' {
		t.Fatalf("reply %q", r)
	}
	s.peer.Write(startup())
	expectRefusal(t, s.peer, "pg-connect accepts only encrypted connections, and this PostgreSQL server doesn't accept TLS.")
	<-fin
	if got := backendGot(t, pg); !bytes.Equal(got, request(sslRequest)) {
		t.Fatalf("the backend got %x; the startup message must not reach it", got)
	}
	if st := e.m.Stats(); st.RefusedNoTLS != 1 {
		t.Fatalf("%+v", st)
	}
}

func TestTLSSilentPeerTimesOut(t *testing.T) {
	e, _ := tlsEnv(t, 'S')
	s := e.syn(peerA)
	start := time.Now()
	_, fin := e.open(s)
	select {
	case <-fin:
	case <-time.After(5 * time.Second):
		t.Fatal("a silent peer held the session")
	}
	if d := time.Since(start); d < 900*time.Millisecond {
		t.Fatalf("ended after %v, before the setup timeout", d)
	}
	if st := e.m.Stats(); st.RefusedNoTLS != 1 || st.Open != 0 {
		t.Fatalf("%+v", st)
	}
}

// With the check off, a session in clear text is relayed from its first byte, and
// turning it on applies to the next session.
func TestTLSCheckOffAndLive(t *testing.T) {
	e, pg := tlsEnv(t, 'S')
	e.m.SetRequireTLS(false)
	s := e.syn(peerA)
	_, fin := e.open(s)
	msg := startup()
	s.peer.Write(msg)
	if r := readN(t, s.peer, 8); !bytes.Equal(r, msg[:8]) {
		t.Fatalf("echo %x", r)
	}
	finish(t, s, fin)
	if got := backendGot(t, pg); !bytes.Equal(got, msg) {
		t.Fatalf("backend got %x", got)
	}
	e.m.SetRequireTLS(true)
	s = e.syn(peerA)
	_, fin = e.open(s)
	s.peer.Write(startup())
	expectRefusal(t, s.peer, "pg-connect accepts only encrypted connections.")
	<-fin
}

// A reload that closes a session during the check counts as a reload, not a refusal.
func TestTLSCheckInterruptedByReload(t *testing.T) {
	e, _ := tlsEnv(t, 'S')
	s := e.syn(peerA)
	_, fin := e.open(s)
	waitFor(t, "session registered", func() bool { return e.m.Stats().Open == 1 })
	*e.polText = "fd20:0:ff:b::/64 127.0.1.18\n"
	if err := e.m.Reload(e.readPolicy); err != nil {
		t.Fatal(err)
	}
	select {
	case <-fin:
	case <-time.After(5 * time.Second):
		t.Fatal("session did not end")
	}
	if st := e.m.Stats(); st.ClosedByReload != 1 || st.RefusedNoTLS != 0 {
		t.Fatalf("%+v", st)
	}
}
