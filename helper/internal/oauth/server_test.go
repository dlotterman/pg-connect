//go:build testhooks

package oauth

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeVerifier struct {
	mu    sync.Mutex
	calls int
	fn    func(token string) (Result, error)
}

func (f *fakeVerifier) Verify(ctx context.Context, token string) (Result, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	return f.fn(token)
}

func shortDir(t *testing.T) string {
	d, err := os.MkdirTemp("", "oa")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

type srvEnv struct {
	path string
	srv  *Server
	ln   *net.UnixListener
	logs *lockedWriter
	done chan struct{}
}

func startServer(t *testing.T, v Verifying, tweak func(*Server)) *srvEnv {
	t.Helper()
	path := filepath.Join(shortDir(t), "s.sock")
	ln, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	logs := &lockedWriter{w: &bytes.Buffer{}}
	s := &Server{Verifier: v, Log: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})), RequestTimeout: 2 * time.Second}
	if tweak != nil {
		tweak(s)
	}
	e := &srvEnv{path: path, srv: s, ln: ln, logs: logs, done: make(chan struct{})}
	go func() { s.Serve(ln); close(e.done) }()
	t.Cleanup(func() { ln.Close(); <-e.done })
	return e
}

// call sends raw bytes and returns the first response line ("" on EOF).
func (e *srvEnv) call(t *testing.T, raw string) (response, string) {
	t.Helper()
	c, err := net.DialTimeout("unix", e.path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	_, _ = c.Write([]byte(raw))
	line, _ := bufio.NewReader(c).ReadString('\n')
	var r response
	if line != "" {
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("response is not JSON: %q", line)
		}
	}
	return r, line
}

func okVerifier() *fakeVerifier {
	return &fakeVerifier{fn: func(tok string) (Result, error) {
		if tok == "good" {
			return Result{AuthnID: `a"b\c<d>&é@example.test`, JTIHash: "deadbeef"}, nil
		}
		return Result{}, reject(ReasonBadSignature)
	}}
}

func TestServerRoundTripAndSocketMode(t *testing.T) {
	e := startServer(t, okVerifier(), nil)
	fi, err := os.Stat(e.path)
	if err != nil || fi.Mode().Perm() != 0o600 || fi.Mode()&os.ModeSocket == 0 {
		t.Fatalf("socket mode %v err %v", fi.Mode(), err)
	}
	r, line := e.call(t, `{"v":1,"token":"good","role":"alice"}`+"\n")
	if !r.OK || r.V != 1 || r.AuthnID != `a"b\c<d>&é@example.test` || r.Reason != "" {
		t.Fatalf("got %q", line)
	}
	if !strings.Contains(line, "<d>&") || strings.Contains(line, `\u00`) {
		t.Fatalf("HTML escaping should be off: %q", line)
	}
	r, line = e.call(t, `{"v":1,"token":"bad","role":"alice"}`+"\n")
	if r.OK || r.Reason != ReasonBadSignature || r.AuthnID != "" || strings.Contains(line, "bad\"") {
		t.Fatalf("got %q", line)
	}
}

func TestServerBadRequests(t *testing.T) {
	v := okVerifier()
	e := startServer(t, v, nil)
	big := strings.Repeat("a", MaxRequestBytes)
	cases := map[string]struct{ in, reason string }{
		"not json":         {"hello\n", ReasonBadRequest},
		"empty line":       {"\n", ReasonBadRequest},
		"truncated json":   {`{"v":1,"token":"good"` + "\n", ReasonBadRequest},
		"array":            {`[1,2]` + "\n", ReasonBadRequest},
		"wrong version":    {`{"v":2,"token":"good","role":"r"}` + "\n", ReasonBadRequest},
		"no version":       {`{"token":"good","role":"r"}` + "\n", ReasonBadRequest},
		"no token":         {`{"v":1,"role":"r"}` + "\n", ReasonBadRequest},
		"empty token":      {`{"v":1,"token":"","role":"r"}` + "\n", ReasonBadRequest},
		"no role":          {`{"v":1,"token":"good"}` + "\n", ReasonBadRequest},
		"token not string": {`{"v":1,"token":5,"role":"r"}` + "\n", ReasonBadRequest},
		"unknown field":    {`{"v":1,"token":"good","role":"r","x":1}` + "\n", ReasonBadRequest},
		"trailing garbage": {`{"v":1,"token":"good","role":"r"} {}` + "\n", ReasonBadRequest},
		"long role":        {`{"v":1,"token":"good","role":"` + strings.Repeat("r", 600) + `"}` + "\n", ReasonBadRequest},
		"no newline, EOF":  {`{"v":1,"token":"good","role":"r"}`, ReasonBadRequest},
		"oversize, no NL":  {big + big, ReasonRequestLarge},
		"oversize line":    {`{"v":1,"token":"` + big + `","role":"r"}` + "\n", ReasonRequestLarge},
	}
	for name, c := range cases {
		r, line := e.call(t, c.in)
		if r.OK || r.Reason != c.reason || r.V != 1 {
			t.Errorf("%s: got %q, want reason %s", name, line, c.reason)
		}
	}
	if v.calls != 0 {
		t.Fatalf("the verifier ran for %d malformed requests", v.calls)
	}
	// The largest legal request is accepted: a 16 KiB token plus envelope.
	tok := strings.Repeat("a", MaxTokenBytes)
	_, line := e.call(t, `{"v":1,"token":"`+tok+`","role":"alice"}`+"\n")
	if !strings.Contains(line, ReasonBadSignature) {
		t.Fatalf("a 16 KiB token must reach the verifier: %q", line)
	}
	// And the server is still healthy.
	if r, _ := e.call(t, `{"v":1,"token":"good","role":"r"}`+"\n"); !r.OK {
		t.Fatal("server did not survive the bad requests")
	}
}

func TestServerSlowClientTimesOut(t *testing.T) {
	e := startServer(t, okVerifier(), func(s *Server) { s.RequestTimeout = 400 * time.Millisecond })
	c, err := net.Dial("unix", e.path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	start := time.Now()
	c.Write([]byte(`{"v":1,"tok`)) // and then nothing
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	line, _ := bufio.NewReader(c).ReadString('\n')
	took := time.Since(start)
	if !strings.Contains(line, ReasonBadRequest) || took > 1500*time.Millisecond || took < 300*time.Millisecond {
		t.Fatalf("slow client: %q after %v", line, took)
	}
	// A drip-feeding client does not extend the deadline.
	c2, _ := net.Dial("unix", e.path)
	defer c2.Close()
	start = time.Now()
	go func() {
		for i := 0; i < 50; i++ {
			if _, err := c2.Write([]byte("{")); err != nil {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()
	_ = c2.SetDeadline(time.Now().Add(5 * time.Second))
	line, _ = bufio.NewReader(c2).ReadString('\n')
	if !strings.Contains(line, ReasonBadRequest) || time.Since(start) > 1500*time.Millisecond {
		t.Fatalf("drip client: %q after %v", line, time.Since(start))
	}
	if r, _ := e.call(t, `{"v":1,"token":"good","role":"r"}`+"\n"); !r.OK {
		t.Fatal("server stuck after slow clients")
	}
}

func TestServerPeerCredentialMismatch(t *testing.T) {
	v := okVerifier()
	e := startServer(t, v, func(s *Server) { s.PeerUID = func() uint32 { return uint32(os.Geteuid()) + 4242 } })
	r, line := e.call(t, `{"v":1,"token":"good","role":"r"}`+"\n")
	if line != "" || r.OK {
		t.Fatalf("a peer with another uid got an answer: %q", line)
	}
	if v.calls != 0 || !strings.Contains(e.logs.String(), "another user") {
		t.Fatalf("verifier calls %d, log %q", v.calls, e.logs.String())
	}
	if !strings.Contains(e.srv.Summary(), "peer_rejected=1") {
		t.Fatalf("summary %q", e.srv.Summary())
	}
}

func TestServerBusy(t *testing.T) {
	release := make(chan struct{})
	v := &fakeVerifier{fn: func(string) (Result, error) { <-release; return Result{AuthnID: "x"}, nil }}
	e := startServer(t, v, func(s *Server) { s.RequestTimeout = 10 * time.Second })
	var wg sync.WaitGroup
	for range maxConns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.call(t, `{"v":1,"token":"t","role":"r"}`+"\n")
		}()
	}
	for i := 0; i < 100; i++ { // wait until all are inside the verifier
		v.mu.Lock()
		n := v.calls
		v.mu.Unlock()
		if n == maxConns {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	r, _ := e.call(t, `{"v":1,"token":"t","role":"r"}`+"\n")
	if r.Reason != ReasonBusy {
		t.Fatalf("the 65th concurrent request got %+v", r)
	}
	close(release)
	wg.Wait()
}

func TestListenStaleLiveAndForeign(t *testing.T) {
	d := shortDir(t)
	p := filepath.Join(d, "s.sock")
	// A stale socket file (nobody listening) is replaced.
	l1, err := net.ListenUnix("unix", &net.UnixAddr{Name: p, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	l1.SetUnlinkOnClose(false)
	l1.Close()
	if _, err := os.Lstat(p); err != nil {
		t.Fatal("setup: stale socket missing")
	}
	l2, err := Listen(p)
	if err != nil {
		t.Fatalf("stale socket not replaced: %v", err)
	}
	// A live one is refused.
	if _, err := Listen(p); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("live socket: %v", err)
	}
	l2.Close()
	if _, err := os.Lstat(p); err == nil {
		t.Fatal("the socket file must be removed on close")
	}
	// A regular file is never deleted.
	f := filepath.Join(d, "file")
	os.WriteFile(f, []byte("x"), 0o600)
	if _, err := Listen(f); err == nil {
		t.Fatal("replaced a regular file")
	}
	if _, err := os.Stat(f); err != nil {
		t.Fatal("regular file was removed")
	}
	// Path limits.
	if _, err := Listen("relative.sock"); err == nil {
		t.Fatal("relative path accepted")
	}
	if _, err := Listen("/" + strings.Repeat("a", MaxSocketPath)); err == nil {
		t.Fatal("over-long path accepted")
	}
}

// secrets: tokens (and any piece of them) never reach the logs or responses.
func TestNoTokenInLogsOrResponses(t *testing.T) {
	ev := newEnv(t, "email")
	// The server shares the verifier's log (one writer), as in the helper.
	e := startServer(t, ev.v, func(s *Server) { s.Log = ev.v.log })
	ev.ok(ev.mint(ev.rs, nil), "alice@example.test") // load the keys first
	logs := ev.lw

	now := ev.clk.Now()
	secret := "SECRETCLAIM-9f3a"
	toks := map[string]string{
		"good":     ev.mint(ev.rs, map[string]any{"jti": "jti-secret-77", "private": secret}),
		"expired":  ev.mint(ev.rs, map[string]any{"exp": now.Add(-time.Hour).Unix(), "private": secret}),
		"audience": ev.mint(ev.rs, map[string]any{"aud": "x", "private": secret}),
		"issuer":   ev.mint(ev.rs, map[string]any{"iss": "https://evil", "private": secret}),
		"noid":     ev.mint(ev.rs, map[string]any{"email": nil, "private": secret}),
		"unknownkid": func() string {
			k, _ := ev.is.AddKey("hidden", "RS256")
			return ev.mint(k, map[string]any{"private": secret})
		}(),
		"tamper": func() string {
			s := ev.mint(ev.rs, map[string]any{"private": secret})
			return s[:len(s)-6] + "AAAAAA"
		}(),
		"junk": "AAAA.BBBB.CCCC",
	}
	for name, tok := range toks {
		_, line := e.call(t, `{"v":1,"token":"`+tok+`","role":"alice"}`+"\n")
		if line == "" {
			t.Fatalf("%s: no response", name)
		}
		for _, part := range append(strings.Split(tok, "."), tok, secret) {
			if len(part) > 3 && (strings.Contains(line, part) || strings.Contains(logs.String(), part)) {
				t.Fatalf("%s: a token fragment %q leaked into a response or the log\nresponse: %s\nlog:\n%s", name, part, line, logs.String())
			}
		}
	}
	out := logs.String()
	if strings.Contains(out, "jti-secret-77") || strings.Contains(out, "alice") || strings.Contains(out, "alice@example.test") {
		t.Fatalf("raw jti, role or identity in the log:\n%s", out)
	}
	if !strings.Contains(out, "oauth: accepted") || !strings.Contains(out, "jti=") {
		t.Fatalf("expected an accept line with a jti hash:\n%s", out)
	}
	// Bad requests do not echo their bytes either.
	_, line := e.call(t, "SECRETJUNK-1234\n")
	if strings.Contains(line, "SECRETJUNK") || strings.Contains(logs.String(), "SECRETJUNK") {
		t.Fatal("bad request bytes echoed")
	}
	// Reasons are counted.
	if s := e.srv.Summary(); !strings.Contains(s, "accepted=1") || !strings.Contains(s, "expired=1") || !strings.Contains(s, "audience_mismatch=1") {
		t.Fatalf("summary %q", s)
	}
}
