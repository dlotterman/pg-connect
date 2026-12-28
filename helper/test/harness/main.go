//go:build harness

// pgc-harness: TEST-ONLY (build tag harness; never part of pg-connect-helper). Runs masquetest (patched with CheckToken and CAPEM),
// puts a second gVisor netstack (the "remote clients") behind the provider's
// Handler + Inject, and bridges local TCP ports into that stack:
//
//	psql -> 127.0.0.1:6432 -> [peer netstack fd20:0:ff:a::1] -> Handler/Inject
//	     -> MASQUE session -> helper netstack [prefix+1]:5432 -> postgres
//
// It is deliberately a separate binary from pgc-helper. In this spike nothing
// enforces peer source addresses (a real provider would): each bridge port
// simply dials from a chosen peer address.
//
// Subcommand `ctl <cmd...>` talks to a running harness (control socket).
package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.datum.net/connect-go/masque/masquetest"

	"pg-connect/helper/internal/dck1"
	"pg-connect/helper/internal/netstack"
)

// tbShim satisfies testing.TB outside a test binary: embedding the interface
// supplies the unexported method; only what masquetest.New calls is real.
type tbShim struct {
	testing.TB
	mu       sync.Mutex
	cleanups []func()
}

func (t *tbShim) Helper()          {}
func (t *tbShim) Cleanup(f func()) { t.mu.Lock(); t.cleanups = append(t.cleanups, f); t.mu.Unlock() }
func (t *tbShim) Fatalf(f string, a ...any) {
	fmt.Fprintf(os.Stderr, "harness fatal: "+f+"\n", a...)
	os.Exit(1)
}
func (t *tbShim) runCleanups() {
	for i := len(t.cleanups) - 1; i >= 0; i-- {
		t.cleanups[i]()
	}
}

func main() {
	// masquetest's HTTP/2 server needs Extended CONNECT; Go reads this at
	// startup, so re-exec once with it set (masquetest.Main does the same
	// for test binaries).
	if os.Getenv("GODEBUG") == "" || !strings.Contains(os.Getenv("GODEBUG"), "http2xconnect=1") {
		env := append(os.Environ(), "GODEBUG=http2xconnect=1")
		if err := syscall.Exec(mustExe(), os.Args, env); err != nil {
			fmt.Fprintln(os.Stderr, "re-exec:", err)
			os.Exit(1)
		}
	}
	if len(os.Args) > 2 && os.Args[1] == "pubkey" { // pubkey <seed-hex-file>
		b, err := os.ReadFile(os.Args[2])
		must(err)
		seed, err := hex.DecodeString(strings.TrimSpace(string(b)))
		must(err)
		k, err := dck1.KeyFromSeed(seed)
		must(err)
		fmt.Println(hex.EncodeToString(k.Public().(ed25519.PublicKey)))
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "sup" {
		os.Exit(supMain(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "tokenreuse" {
		os.Exit(tokenReuse(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "ctl" {
		os.Exit(ctl(os.Args[2:]))
	}
	os.Exit(serve())
}

func mustExe() string {
	p, err := os.Readlink("/proc/self/exe")
	if err != nil {
		return os.Args[0]
	}
	return p
}

type harness struct {
	log      *slog.Logger
	prov     *masquetest.Provider
	peer     *netstack.Net
	peerDev  interface{ Close() error }
	prefix   atomic.Pointer[netip.Prefix]
	vpc      string
	grantOut string
	allowKey atomic.Pointer[ed25519.PublicKey]
	authHost string
	checks   atomic.Int64

	// spend: when on, each dck1 token opens one session, as a gateway does
	// since it records the key tokens it accepts; a repeat gets 503,
	// token_in_use and Retry-After.
	spendOn    atomic.Bool
	spendAfter atomic.Int64 // Retry-After seconds
	spentMu    sync.Mutex
	spent      map[[sha256.Size]byte]time.Time // token digest -> forget after
	reused     atomic.Int64                    // repeats refused
}

func (h *harness) helperAddr() netip.Addr { return h.prefix.Load().Addr().Next() }

func serve() int {
	var (
		token     = flag.String("token", "", "bearer token the provider accepts (default masquetest's)")
		allowKey  = flag.String("allow-key", "", "hex Ed25519 public key: accept dck1 tokens for it instead of the bearer")
		prefixS   = flag.String("prefix", "fd00:0:1::/96", "prefix the provider assigns")
		routesS   = flag.String("routes", "fd20:0:ff::/48", "routes it advertises")
		caOut     = flag.String("ca-out", "", "write the provider CA (PEM) here")
		grantOut  = flag.String("grant-out", "", "write a bearer grant JSON {credential,vpc} here")
		infoOut   = flag.String("info-out", "", "write authority/vpc lines here")
		refuseH3  = flag.Int("refuse-h3", 0, "answer HTTP/3 requests with this status (forces the h2 fallback)")
		disableH3 = flag.Bool("disable-h3", false, "do not answer UDP at all")
		bridges   = flag.String("bridge", "6432=fd20:0:ff:a::1", "comma list localPort=peerAddr; each port is a TCP entry into the peer netstack, dialing from peerAddr")
		target    = flag.Int("target-port", 5432, "port on the helper address the bridges dial")
		ctlAddr   = flag.String("ctl", "127.0.0.1:7000", "control listener")
		routeDly  = flag.Duration("route-delay", 0, "delay route advertisement")
		contracts = flag.String("contract-versions", "", "comma list of contract versions the provider accepts (default masquetest's)")
		spendTok  = flag.Bool("spend-tokens", false, "accept each dck1 token once; refuse a repeat with 503 token_in_use, as a gateway does")
	)
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	h := &harness{log: log}

	prefix := netip.MustParsePrefix(*prefixS)
	h.prefix.Store(&prefix)
	var routes []netip.Prefix
	for _, s := range strings.Split(*routesS, ",") {
		routes = append(routes, netip.MustParsePrefix(strings.TrimSpace(s)))
	}

	opts := masquetest.Options{Token: *token, Prefix: prefix, Routes: routes, RouteDelay: *routeDly,
		DisableHTTP3: *disableH3, Handler: h.handler}
	if *allowKey != "" {
		b, err := hex.DecodeString(*allowKey)
		if err != nil || len(b) != 32 {
			fmt.Fprintln(os.Stderr, "bad --allow-key")
			return 2
		}
		pk := ed25519.PublicKey(b)
		h.allowKey.Store(&pk)
	}
	if *contracts != "" {
		opts.ContractVersions = strings.Split(*contracts, ",")
	}
	opts.CheckToken = h.checkToken
	opts.Spend = h.spend
	h.spendOn.Store(*spendTok)
	h.spendAfter.Store(1)
	// A gateway host, not an address, as a Connector key needs: the helper
	// dials the endpoint below and verifies the certificate as localhost.
	opts.Host = "localhost"
	tb := &tbShim{}
	defer tb.runCleanups()
	h.prov = masquetest.New(tb, opts)
	h.vpc = masquetest.DefaultVPC
	h.authHost = h.prov.Authority()
	if *refuseH3 != 0 {
		h.prov.RefuseHTTP3(*refuseH3)
	}

	// peer netstack: one NIC carrying every peer identity.
	var peerAddrs []netip.Addr
	ports := map[int]netip.Addr{}
	for _, kv := range strings.Split(*bridges, ",") {
		p, a, ok := strings.Cut(strings.TrimSpace(kv), "=")
		n, err := strconv.Atoi(p)
		ad, err2 := netip.ParseAddr(a)
		if !ok || err != nil || err2 != nil {
			fmt.Fprintln(os.Stderr, "bad --bridge", kv)
			return 2
		}
		ports[n] = ad
		peerAddrs = append(peerAddrs, ad)
	}
	pdev, pnet, err := netstack.CreateNetTUN(peerAddrs, 1280)
	if err != nil {
		fmt.Fprintln(os.Stderr, "peer netstack:", err)
		return 1
	}
	h.peer, h.peerDev = pnet, pdev
	go h.peerToProvider(pdev)

	if *caOut != "" {
		must(os.WriteFile(*caOut, h.prov.CAPEM(), 0o644))
	}
	if *grantOut != "" {
		h.grantOut = *grantOut
		h.writeGrant(h.prov.Token())
	}
	if *infoOut != "" {
		must(os.WriteFile(*infoOut, []byte(fmt.Sprintf("authority=%s\nendpoint=%s\nvpc=%s\nprefix=%s\nhelper_addr=%s\n",
			h.prov.Authority(), h.prov.Config().Endpoint, h.vpc, prefix, h.helperAddr())), 0o644))
	}

	for p, a := range ports {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err != nil {
			fmt.Fprintln(os.Stderr, "bridge listen:", err)
			return 1
		}
		go h.bridge(ln, a, *target)
	}
	cl, err := net.Listen("tcp", *ctlAddr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "ctl listen:", err)
		return 1
	}
	go h.ctlServe(cl)
	log.Info("READY harness", "authority", h.prov.Authority(), "vpc", h.vpc, "prefix", prefix, "helper_addr", h.helperAddr(), "bridges", *bridges)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()
	_ = pdev.Close()
	return 0
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func (h *harness) writeGrant(tok string) {
	if h.grantOut == "" {
		return
	}
	b, _ := json.Marshal(map[string]string{"credential": tok, "vpc": h.vpc})
	must(os.WriteFile(h.grantOut, b, 0o600))
}

// checkToken is masquetest's replaced token check. Without --allow-key it is
// the same exact-string compare masquetest does.
func (h *harness) checkToken(token, vpc, authority string) bool {
	h.checks.Add(1)
	if pk := h.allowKey.Load(); pk != nil {
		host := authority
		if i := strings.LastIndex(host, ":"); i >= 0 {
			host = host[:i]
		}
		err := dck1.Verify(token, *pk, vpc, host, time.Now())
		if err != nil {
			h.log.Warn("dck1 refused", "err", err)
		} else {
			h.log.Info("dck1 accepted")
		}
		return err == nil
	}
	return token == h.prov.Token()
}

// spend records a dck1 token the provider is about to admit. With spending
// on, a token seen before is refused as the gateway refuses it: 503 with
// reason token_in_use and a Retry-After, before the live session is touched.
// Bearer grants are not key tokens and are never spent.
func (h *harness) spend(token string) (int, http.Header) {
	if !h.spendOn.Load() || !strings.HasPrefix(token, "dck1.") {
		return 0, nil
	}
	d := sha256.Sum256([]byte(token))
	now := time.Now()
	h.spentMu.Lock()
	defer h.spentMu.Unlock()
	for k, until := range h.spent {
		if now.After(until) {
			delete(h.spent, k)
		}
	}
	if _, ok := h.spent[d]; ok {
		h.reused.Add(1)
		h.log.Warn("dck1 token already used: 503 token_in_use")
		return http.StatusServiceUnavailable, http.Header{
			"Retry-After":  {strconv.FormatInt(h.spendAfter.Load(), 10)},
			"Proxy-Status": {`galactic-connectip; error=destination_unavailable; details="authority: token_in_use"`},
		}
	}
	if h.spent == nil {
		h.spent = map[[sha256.Size]byte]time.Time{}
	}
	// A token can't be valid past exp + 60 s, and exp - iat is at most 300 s.
	h.spent[d] = now.Add(6 * time.Minute)
	return 0, nil
}

// handler: a packet the helper client sent into the provider goes into the
// peer netstack. Replies come back asynchronously via Inject.
func (h *harness) handler(pkt []byte) [][]byte {
	cp := append([]byte(nil), pkt...)
	_, _ = h.peerDev.(interface {
		Write([][]byte, int) (int, error)
	}).Write([][]byte{cp}, 0)
	return nil
}

func (h *harness) peerToProvider(dev interface {
	Read([][]byte, []int, int) (int, error)
}) {
	bufs := [][]byte{make([]byte, 65535)}
	sizes := make([]int, 1)
	var dropped uint64
	for {
		n, err := dev.Read(bufs, sizes, 0)
		if err != nil {
			return
		}
		if n == 0 {
			continue
		}
		pkt := append([]byte(nil), bufs[0][:sizes[0]]...)
		if err := h.prov.SendPacket(pkt); err != nil {
			dropped++ // no session: TCP retransmits later
			if dropped == 1 || dropped%1000 == 0 {
				h.log.Debug("inject dropped (no session)", "total", dropped)
			}
		}
	}
}

func (h *harness) bridge(ln net.Listener, peer netip.Addr, port int) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			dst := netip.AddrPortFrom(h.helperAddr(), uint16(port))
			t, err := h.peer.DialContextTCPFrom(ctx, netip.AddrPortFrom(peer, 0), dst)
			if err != nil {
				h.log.Warn("bridge dial failed", "peer", peer, "dst", dst, "err", err)
				_ = c.Close()
				return
			}
			h.log.Debug("bridge up", "peer", peer, "dst", dst)
			var wg sync.WaitGroup
			wg.Add(2)
			cp := func(d, s net.Conn) {
				defer wg.Done()
				_, err := io.Copy(d, s)
				if cw, ok := d.(interface{ CloseWrite() error }); ok && err == nil {
					_ = cw.CloseWrite()
				} else {
					_ = d.Close()
					_ = s.Close()
				}
			}
			go cp(t, c)
			go cp(c, t)
			wg.Wait()
			_ = t.Close()
			_ = c.Close()
		}()
	}
}

// ---- control ----

func (h *harness) ctlServe(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			line, _ := bufio.NewReader(c).ReadString('\n')
			fmt.Fprintln(c, h.exec(strings.Fields(line)))
		}()
	}
}

func (h *harness) exec(f []string) string {
	if len(f) == 0 {
		return "ERR empty"
	}
	switch f[0] {
	case "allow-key", "refuse-h3", "assign", "end-session-reason", "refuse", "spend-tokens":
		if len(f) < 2 {
			return "ERR usage: " + f[0] + " <argument>"
		}
	}
	switch f[0] {
	case "end-session":
		h.prov.EndSession()
		return "OK"
	case "end-session-reason": // end-session-reason N: SESSION_END with reason N (1 replaced, 2 credential, 3 newer session)
		n, err := strconv.ParseUint(f[1], 10, 64)
		if err != nil {
			return "ERR bad reason"
		}
		h.prov.EndSessionWithReason(n)
		return "OK"
	case "refuse": // refuse CODE [RETRY_AFTER_S]: answer every admitted request with CODE; 0 admits again
		n, err := strconv.Atoi(f[1])
		if err != nil {
			return "ERR bad code"
		}
		var hdr http.Header
		if len(f) > 2 {
			hdr = http.Header{"Retry-After": {f[2]}}
		}
		h.prov.Refuse(n, hdr)
		return "OK"
	case "requests": // requests: one "transport status unix-ms" line per request, oldest first
		var b strings.Builder
		for _, r := range h.prov.Requests() {
			fmt.Fprintf(&b, "%s %d %d;", r.HTTP, r.Status, r.Time.UnixMilli())
		}
		return b.String()
	case "set-token": // set-token TOKEN [write-grant]
		if len(f) < 2 {
			return "ERR usage"
		}
		h.prov.SetToken(f[1])
		if len(f) > 2 && f[2] == "write-grant" {
			h.writeGrant(f[1])
		}
		return "OK"
	case "bearer": // back to the plain bearer-token check
		h.allowKey.Store(nil)
		return "OK"
	case "deny-key": // switch dck1 verification to a key nobody holds
		pk := ed25519.PublicKey(make([]byte, 32))
		h.allowKey.Store(&pk)
		return "OK"
	case "allow-key":
		b, err := hex.DecodeString(f[1])
		if err != nil || len(b) != 32 {
			return "ERR bad key"
		}
		pk := ed25519.PublicKey(b)
		h.allowKey.Store(&pk)
		return "OK"
	case "refuse-h3":
		n, _ := strconv.Atoi(f[1])
		h.prov.RefuseHTTP3(n)
		return "OK"
	case "assign":
		p, err := netip.ParsePrefix(f[1])
		if err != nil {
			return "ERR " + err.Error()
		}
		h.prefix.Store(&p)
		if err := assign(h.prov, p); err != nil {
			return "ERR " + err.Error()
		}
		return "OK helper_addr=" + h.helperAddr().String()
	case "dial": // dial <peerAddr> [port]: one TCP connection from a peer identity; says how it ended
		if len(f) < 2 {
			return "ERR usage: dial <peerAddr> [port]"
		}
		return h.dial(f[1:])
	case "spend-tokens": // spend-tokens on|off [RETRY_AFTER_S]: accept each dck1 token once
		if len(f) > 2 {
			n, err := strconv.ParseInt(f[2], 10, 64)
			if err != nil || n < 1 {
				return "ERR bad Retry-After"
			}
			h.spendAfter.Store(n)
		}
		h.spendOn.Store(f[1] == "on")
		return "OK"
	case "reused": // reused: how many repeated tokens were refused
		return strconv.FormatInt(h.reused.Load(), 10)
	case "admitted":
		return strings.Join(h.prov.Admitted(), ",")
	case "status":
		return fmt.Sprintf("admitted=%s checks=%d helper_addr=%s", strings.Join(h.prov.Admitted(), ","), h.checks.Load(), h.helperAddr())
	}
	return "ERR unknown command"
}

func ctl(args []string) int {
	addr := os.Getenv("PGC_CTL")
	if addr == "" {
		addr = "127.0.0.1:7000"
	}
	c, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer c.Close()
	fmt.Fprintln(c, strings.Join(args, " "))
	out, _ := io.ReadAll(c)
	fmt.Print(string(out))
	if strings.HasPrefix(string(out), "ERR") {
		return 1
	}
	return 0
}

// dial opens one TCP connection to the helper from a peer identity and
// reports how it ended: refused (an RST: the helper's policy or limits said
// no before any socket existed), connected (handshake completed; then what
// the helper did within 1.5 s), or a timeout.
func (h *harness) dial(f []string) string {
	peer, err := netip.ParseAddr(f[0])
	if err != nil {
		return "ERR " + err.Error()
	}
	port := 5432
	if len(f) > 1 {
		port, _ = strconv.Atoi(f[1])
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	t0 := time.Now()
	c, err := h.peer.DialContextTCPFrom(ctx, netip.AddrPortFrom(peer, 0), netip.AddrPortFrom(h.helperAddr(), uint16(port)))
	if err != nil {
		kind := "error"
		switch {
		case strings.Contains(err.Error(), "refused"):
			kind = "refused" // ECONNREFUSED: the SYN was answered with an RST
		case errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "timed out"):
			kind = "timeout"
		}
		return fmt.Sprintf("result=%s after=%v err=%q", kind, time.Since(t0).Round(time.Millisecond), err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(1500 * time.Millisecond))
	n, err := c.Read(make([]byte, 1))
	what := "idle (still open after 1.5 s)"
	switch {
	case n > 0:
		what = "data"
	case errors.Is(err, io.EOF):
		what = "EOF (FIN after the handshake)"
	case err != nil && !strings.Contains(err.Error(), "timeout") && !strings.Contains(err.Error(), "deadline"):
		what = "error: " + err.Error()
	}
	return fmt.Sprintf("result=connected then=%s", what)
}
