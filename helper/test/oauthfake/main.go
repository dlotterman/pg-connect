//go:build testhooks

// oauthfake: test-only tools for the OAuth integration tests (no real issuer,
// no real tokens).
//
//	oauthfake serve  --listen ADDR --issuer URL --dir DIR --ca-out FILE [--host H]...
//	oauthfake newkey --dir DIR --kid K --alg RS256|ES256
//	oauthfake rmkey  --dir DIR --kid K
//	oauthfake mint   --dir DIR --issuer URL --aud A --out FILE [--kid K] [--alg A]
//	                 [--claims JSON] [--tamper] [--key KID] [--hmac-public-key]
//	oauthfake stub   --socket PATH --mode blackhole|garbage|nojson|noauthn|bigline|partial|drip|ok|okesc [--authn S]
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"pg-connect/helper/test/fakeissuer"
)

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

func die(err error) {
	fmt.Fprintln(os.Stderr, "oauthfake:", err)
	os.Exit(1)
}

func main() {
	if len(os.Args) < 2 {
		die(fmt.Errorf("usage: oauthfake serve|newkey|rmkey|mint|stub"))
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:0", "")
	issuer := fs.String("issuer", "", "")
	dir := fs.String("dir", "", "")
	caOut := fs.String("ca-out", "", "")
	kid := fs.String("kid", "", "")
	alg := fs.String("alg", "", "")
	aud := fs.String("aud", "", "")
	out := fs.String("out", "", "")
	claims := fs.String("claims", "", "")
	tamper := fs.Bool("tamper", false, "")
	keyKID := fs.String("key", "", "")
	hmacPub := fs.Bool("hmac-public-key", false, "")
	cc := fs.String("cache-control", "max-age=3600", "")
	socket := fs.String("socket", "", "")
	mode := fs.String("mode", "", "")
	authn := fs.String("authn", "", "")
	var hosts multi
	fs.Var(&hosts, "host", "")
	_ = fs.Parse(os.Args[2:])

	switch os.Args[1] {
	case "serve":
		is, err := fakeissuer.Start(fakeissuer.Options{Addr: *listen, Hosts: hosts, Dir: *dir, CAOut: *caOut, Issuer: *issuer})
		if err != nil {
			die(err)
		}
		is.SetCacheControl(*cc)
		fmt.Println("issuer", is.URL)
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGTERM, os.Interrupt)
		<-sig
		is.Close()
	case "newkey":
		if _, err := openRW(*dir, *issuer).AddKey(*kid, *alg); err != nil {
			die(err)
		}
	case "rmkey":
		openRW(*dir, *issuer).RemoveKey(*kid)
	case "mint":
		is := fakeissuer.Open(*dir, *issuer)
		k := *keyKID
		if k == "" {
			k = *kid
		}
		key, err := is.Key(k)
		if err != nil {
			die(err)
		}
		over, err := fakeissuer.ParseOverride(*claims)
		if err != nil {
			die(err)
		}
		c := fakeissuer.DefaultClaims(*issuer, *aud, time.Now())
		for kk, v := range over {
			if v == nil {
				delete(c, kk)
			} else {
				c[kk] = v
			}
		}
		m := fakeissuer.Mint{Key: key, Claims: c, Tamper: *tamper, Alg: *alg}
		if *kid != "" && *keyKID != "" {
			m.Kid = *kid
		}
		if *hmacPub {
			m.HMAC = key.PublicKeyPEM()
		}
		t, err := m.Token()
		if err != nil {
			die(err)
		}
		if err := os.WriteFile(*out, []byte(t+"\n"), 0o600); err != nil {
			die(err)
		}
	case "stub":
		stub(*socket, *mode, *authn)
	default:
		die(fmt.Errorf("unknown command %q", os.Args[1]))
	}
}

// openRW opens the key directory for writing.
func openRW(dir, issuer string) *fakeissuer.Issuer { return fakeissuer.Open(dir, issuer) }

// stub is a misbehaving helper: it listens on a Unix socket and answers every
// connection in the way MODE says. It never verifies anything.
func stub(path, mode, authn string) {
	_ = os.Remove(path)
	ln, err := net.Listen("unix", path)
	if err != nil {
		die(err)
	}
	_ = os.Chmod(path, 0o600)
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			buf := make([]byte, 64<<10)
			_, _ = c.Read(buf) // take the request line
			write := func(s string) { _, _ = c.Write([]byte(s)) }
			switch mode {
			case "blackhole":
				_, _ = io.Copy(io.Discard, c) // hold the connection open, never answer
			case "garbage":
				write("this is not json\n")
			case "nojson":
				write("{\"v\":1,\"ok\":tru\n")
			case "noauthn":
				write("{\"v\":1,\"ok\":true}\n")
			case "bigline":
				for i := 0; i < 100; i++ {
					write(strings.Repeat("x", 4096))
				}
			case "partial":
				write("{\"v\":1,\"ok\":tr")
				time.Sleep(time.Minute)
			case "drip":
				for _, b := range []byte(strings.Repeat("{ ", 1000)) {
					write(string([]byte{b}))
					time.Sleep(100 * time.Millisecond)
				}
			case "okesc":
				// Hand-written escapes: \u00eb (e-diaeresis), \u0026 (&) and a surrogate pair (U+1F600).
				write("{\"v\":1,\"ok\":true,\"authn_id\":\"ze\\u00eb\\u0026co\\ud83d\\ude00@example.test\"}\n")
			case "ok":
				// Go's default encoder escapes <, > and & as < ...; the
				// validator must decode them.
				b, _ := json.Marshal(map[string]any{"v": 1, "ok": true, "authn_id": authn})
				write(string(b) + "\n")
			}
		}()
	}
}
