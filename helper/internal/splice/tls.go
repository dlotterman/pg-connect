package splice

import (
	"encoding/binary"
	"fmt"
	"io"
	"time"
)

// PostgreSQL's request codes: a message of a length word and one of these opens a
// session before any startup message (protocol section 55.2.10).
const (
	sslRequest    = 80877103
	gssEncRequest = 80877104
	cancelRequest = 80877102
	// tlsHandshake is the first byte of a TLS ClientHello: a client with
	// sslnegotiation=direct (PostgreSQL 17+) starts TLS without asking first.
	tlsHandshake = 0x16
	// maxCancel is the longest CancelRequest: protocol 3.2 allows keys of up to 256 bytes.
	maxCancel = 12 + 256
	// maxStartup is PostgreSQL's limit for a startup message.
	maxStartup = 10000
)

// Errors for peers that don't start TLS. SQLSTATE 28000, as PostgreSQL uses when
// pg_hba.conf refuses a connection without encryption.
const (
	noTLSMessage = "pg-connect accepts only encrypted connections. " +
		"Connect with sslmode=require or stronger, or ask the administrator to turn the check off with pg_connect_configure(require_tls => false)."
	serverNoTLSMessage = "pg-connect accepts only encrypted connections, and this PostgreSQL server doesn't accept TLS. " +
		"Turn on ssl in postgresql.conf, or turn the check off with pg_connect_configure(require_tls => false)."
)

// startTLS reads what the peer sends first and lets the session continue only if
// it starts TLS, so that no session runs in clear text through the Connect
// gateway. It returns "" to relay the session, or why it was refused.
//
// It can't stop a client from sending in clear text: a client set not to use TLS
// sends its startup message (user name, database) first, and that has passed the
// gateway before the helper reads and refuses it. The helper never asks a client
// to go on without TLS.
//
// It allows:
//   - an SSLRequest that the server accepts ('S');
//   - a TLS ClientHello, for direct TLS. The helper only sees that the bytes look
//     like TLS: PostgreSQL does the handshake, and the client verifies the
//     server's certificate (sslmode=verify-full);
//   - a CancelRequest, which carries only a process ID and a key, and which most
//     clients send without TLS.
//
// It declines a GSSENCRequest itself with 'N', so that a client that would prefer
// GSSAPI encryption asks for TLS next, and refuses anything else, such as a
// startup message, with an error the client shows.
//
// Every byte it reads is passed on or answered: the relay starts at the next byte.
func (m *Manager) startTLS(ss *session) string {
	deadline := time.Now().Add(time.Duration(m.setupTimeout.Load()))
	_ = ss.c.SetDeadline(deadline)
	_ = ss.b.SetDeadline(deadline)
	defer func() {
		_ = ss.c.SetDeadline(time.Time{})
		_ = ss.b.SetDeadline(time.Time{})
	}()
	toBackend := countWriter{ss.b, &ss.up, &m.bytesToBackend}
	toPeer := countWriter{ss.c, &ss.down, &m.bytesToPeer}

	var head [8]byte
	declinedGSS := false
	for {
		if _, err := io.ReadFull(ss.c, head[:1]); err != nil {
			return "the peer sent nothing before the setup timeout or closed"
		}
		if head[0] == tlsHandshake {
			if _, err := toBackend.Write(head[:1]); err != nil {
				return "the backend closed"
			}
			return ""
		}
		if _, err := io.ReadFull(ss.c, head[1:]); err != nil {
			return "the peer sent a short first message"
		}
		length := binary.BigEndian.Uint32(head[:4])
		code := binary.BigEndian.Uint32(head[4:])
		switch {
		case code == sslRequest && length == 8:
			if _, err := toBackend.Write(head[:]); err != nil {
				return "the backend closed"
			}
			var reply [1]byte
			if _, err := io.ReadFull(ss.b, reply[:]); err != nil {
				return "the backend didn't answer the SSLRequest"
			}
			if reply[0] == 'S' {
				if _, err := toPeer.Write(reply[:]); err != nil {
					return "the peer closed"
				}
				return ""
			}
			// The server doesn't do TLS. Passing its 'N' on would let a client with
			// sslmode=prefer send its startup message in clear text, so the client gets
			// an error instead. libpq doesn't show the text of an error received
			// during TLS negotiation, so the log carries the reason too.
			if reply[0] == 'N' {
				refuse(toPeer, serverNoTLSMessage)
				return "the PostgreSQL server doesn't accept TLS: turn on ssl in postgresql.conf"
			}
			return fmt.Sprintf("the PostgreSQL server answered the SSLRequest with %q, not TLS", reply[0])
		case code == gssEncRequest && length == 8 && !declinedGSS:
			declinedGSS = true
			if _, err := toPeer.Write([]byte{'N'}); err != nil {
				return "the peer closed"
			}
		case code == cancelRequest && length >= 16 && length <= maxCancel:
			rest := make([]byte, length-8)
			if _, err := io.ReadFull(ss.c, rest); err != nil {
				return "the peer sent a short CancelRequest"
			}
			if _, err := toBackend.Write(append(head[:], rest...)); err != nil {
				return "the backend closed"
			}
			return ""
		default:
			if length >= 8 && length <= maxStartup && discard(ss.c, int64(length-8)) {
				refuse(toPeer, noTLSMessage)
			}
			return "the peer's session didn't start with TLS"
		}
	}
}

func discard(r io.Reader, n int64) bool {
	got, err := io.CopyN(io.Discard, r, n)
	return err == nil && got == n
}

// refuse sends a FATAL ErrorResponse, as the server would, so that the client
// shows why. The client's message has been read, so closing doesn't reset.
func refuse(w io.Writer, message string) {
	var body []byte
	for _, f := range [][2]string{{"S", "FATAL"}, {"V", "FATAL"}, {"C", "28000"}, {"M", message}} {
		body = append(append(append(body, f[0]...), f[1]...), 0)
	}
	body = append(body, 0)
	msg := []byte{'E', 0, 0, 0, 0}
	binary.BigEndian.PutUint32(msg[1:], uint32(len(body)+4))
	_, _ = w.Write(append(msg, body...))
}
