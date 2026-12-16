package oauth

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Socket protocol limits (docs/helper-contract.md "OAuth verification").
const (
	// MaxRequestBytes is the longest request line: a token of up to
	// MaxTokenBytes plus 1 KiB of JSON envelope and role.
	MaxRequestBytes = MaxTokenBytes + 1024
	MaxRoleBytes    = 512
	// MaxSocketPath is the sun_path limit on Linux (108 bytes with the NUL).
	MaxSocketPath = 107
	protocolV     = 1
	maxConns      = 64
	writeTimeout  = 2 * time.Second
)

// Verifying is what the server needs from a Verifier (tests substitute it).
type Verifying interface {
	Verify(ctx context.Context, token string) (Result, error)
}

type request struct {
	V     *int    `json:"v"`
	Token *string `json:"token"`
	Role  *string `json:"role"`
}

type response struct {
	V       int    `json:"v"`
	OK      bool   `json:"ok"`
	AuthnID string `json:"authn_id,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// Server answers the validator's requests on a Unix socket: one JSON line in,
// one JSON line out, one request per connection.
type Server struct {
	Verifier Verifying
	Log      *slog.Logger
	// RequestTimeout bounds one request from accept to response (default 5 s).
	RequestTimeout time.Duration
	// PeerUID is the uid a peer must have (default: this process's euid).
	PeerUID func() uint32

	sem      chan struct{}
	accepted atomic.Uint64
	mu       sync.Mutex
	rejected map[string]uint64
	last     string // summary last logged
	wg       sync.WaitGroup
}

// Listen binds the socket with mode 0600. A stale socket file (nobody
// listening) is replaced; a live one is an error; any other file is left alone.
func Listen(path string) (*net.UnixListener, error) {
	if len(path) == 0 || path[0] != '/' || len(path) > MaxSocketPath || strings.ContainsRune(path, 0) {
		return nil, fmt.Errorf("socket path must be absolute and at most %d bytes", MaxSocketPath)
	}
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("%s exists and is not a socket", path)
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Geteuid() {
			return nil, fmt.Errorf("%s is a socket owned by another user", path)
		}
		if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
			c.Close()
			return nil, fmt.Errorf("%s is in use by another process", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	// The mode is set by the umask at bind, so there is no window with a wider
	// mode; chmod below is belt and braces. The umask is process-wide, hence
	// this runs once at start-up before the helper's goroutines.
	old := syscall.Umask(0o177)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	syscall.Umask(old)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

// Serve accepts until the listener is closed, then waits for requests in
// flight. It returns nil on a closed listener.
func (s *Server) Serve(ln *net.UnixListener) error {
	if s.Log == nil {
		s.Log = slog.New(slog.DiscardHandler)
	}
	if s.RequestTimeout == 0 {
		s.RequestTimeout = 5 * time.Second
	}
	if s.PeerUID == nil {
		s.PeerUID = func() uint32 { return uint32(os.Geteuid()) }
	}
	s.sem = make(chan struct{}, maxConns)
	s.mu.Lock()
	if s.rejected == nil {
		s.rejected = map[string]uint64{}
	}
	s.mu.Unlock()
	delay := 10 * time.Millisecond
	for {
		c, err := ln.AcceptUnix()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				s.wg.Wait()
				return nil
			}
			// EMFILE and friends: back off instead of spinning.
			s.Log.Error("oauth: accept failed", "err", err)
			time.Sleep(delay)
			delay = min(delay*2, time.Second)
			continue
		}
		delay = 10 * time.Millisecond
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer c.Close()
			defer func() {
				if r := recover(); r != nil {
					s.Log.Error("oauth: panic while handling a request", "panic", fmt.Sprint(r))
				}
			}()
			s.handle(c)
		}()
	}
}

func (s *Server) handle(c *net.UnixConn) {
	deadline := time.Now().Add(s.RequestTimeout)
	_ = c.SetDeadline(deadline)
	uid, err := peerUID(c)
	if err != nil || uid != s.PeerUID() {
		// Do not read from, or answer, a peer that is not us.
		s.count("peer_rejected")
		s.Log.Warn("oauth: refusing a connection from another user", "peer_uid", uid, "err", err)
		return
	}
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	default:
		s.count(ReasonBusy)
		s.reply(c, response{V: protocolV, Reason: ReasonBusy})
		return
	}
	req, reason := readRequest(c)
	if reason != "" {
		s.count(reason)
		s.Log.Warn("oauth: rejected", "reason", reason)
		s.reply(c, response{V: protocolV, Reason: reason})
		return
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	res, err := s.Verifier.Verify(ctx, *req.Token)
	if err != nil {
		reason := ReasonOf(err)
		s.count(reason)
		s.Log.Warn("oauth: rejected", "reason", reason)
		s.reply(c, response{V: protocolV, Reason: reason})
		return
	}
	s.accepted.Add(1)
	s.Log.Info("oauth: accepted", "jti", res.JTIHash)
	s.reply(c, response{V: protocolV, OK: true, AuthnID: res.AuthnID})
}

// readRequest reads one line of at most MaxRequestBytes and parses it
// strictly. It returns a reject reason (never the offending bytes).
func readRequest(c io.Reader) (request, string) {
	var req request
	br := bufio.NewReaderSize(io.LimitReader(c, MaxRequestBytes+1), 4096)
	line, err := br.ReadBytes('\n')
	if err != nil {
		if len(line) > MaxRequestBytes {
			return req, ReasonRequestLarge
		}
		return req, ReasonBadRequest // EOF or timeout before the newline
	}
	line = line[:len(line)-1]
	if len(line) > MaxRequestBytes {
		return req, ReasonRequestLarge
	}
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() {
		return req, ReasonBadRequest
	}
	if req.V == nil || *req.V != protocolV || req.Token == nil || *req.Token == "" || req.Role == nil ||
		*req.Role == "" || len(*req.Role) > MaxRoleBytes {
		return req, ReasonBadRequest
	}
	return req, ""
}

func (s *Server) reply(c net.Conn, r response) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(r) // appends the newline
	_ = c.SetWriteDeadline(time.Now().Add(writeTimeout))
	if _, err := c.Write(b.Bytes()); err != nil {
		s.Log.Debug("oauth: could not write the response", "err", err)
	}
}

func (s *Server) count(reason string) {
	s.mu.Lock()
	s.rejected[reason]++
	s.mu.Unlock()
}

// Summary is the counters as a stable one-line string: "accepted=N reason=N ...".
func (s *Server) Summary() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.rejected))
	for k := range s.rejected {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	fmt.Fprintf(&b, "accepted=%d", s.accepted.Load())
	for _, k := range keys {
		fmt.Fprintf(&b, " %s=%d", k, s.rejected[k])
	}
	return b.String()
}

// LogSummary logs the counters if they changed since the last call.
func (s *Server) LogSummary() {
	sum := s.Summary()
	s.mu.Lock()
	changed := sum != s.last
	s.last = sum
	s.mu.Unlock()
	if changed {
		s.Log.Info("oauth: counters (since helper start)", "counters", sum)
	}
}

// peerUID reads SO_PEERCRED.
func peerUID(c *net.UnixConn) (uint32, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, err
	}
	var uid uint32
	var serr error
	if err := raw.Control(func(fd uintptr) {
		var cred *unix.Ucred
		cred, serr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		if serr == nil {
			uid = cred.Uid
		}
	}); err != nil {
		return 0, err
	}
	return uid, serr
}
