//go:build harness

package main

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"go.datum.net/connect-go"
	"go.datum.net/connect-go/credential"
	"go.datum.net/connect-go/masque"
)

// tokenReuse asks a gateway whether it accepts a Connector key token twice.
// It opens a session with one token, closes it, sends the same token again,
// then a new one. It prints what the gateway answered and never the token.
//
//	pgc-harness tokenreuse --authority HOST[:PORT] --vpc VPC --key-file SEED [--endpoint ADDR] [--ca-file PEM] [--http h2|h3]
//
// Exit 0 when the first and the new token were admitted, whatever the
// repeat got; 1 otherwise; 2 for bad arguments.
func tokenReuse(args []string) int {
	fs := flag.NewFlagSet("tokenreuse", flag.ContinueOnError)
	authority := fs.String("authority", "", "gateway host[:port]")
	endpoint := fs.String("endpoint", "", "address to dial instead of the authority")
	vpc := fs.String("vpc", "", "Galactic-VPC")
	keyFile := fs.String("key-file", "", "hex Ed25519 seed (0600)")
	caFile := fs.String("ca-file", "", "PEM roots instead of the system's")
	httpV := fs.String("http", "h2", "h2 or h3")
	if err := fs.Parse(args); err != nil || *authority == "" || *vpc == "" || *keyFile == "" {
		fmt.Fprintln(os.Stderr, "usage: tokenreuse --authority HOST[:PORT] --vpc VPC --key-file SEED [--endpoint ADDR] [--ca-file PEM] [--http h2|h3]")
		return 2
	}
	b, err := os.ReadFile(*keyFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "tokenreuse: key file:", err)
		return 2
	}
	seed, err := hex.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(seed) != ed25519.SeedSize {
		fmt.Fprintln(os.Stderr, "tokenreuse: the key file must hold a 32-byte hex seed")
		return 2
	}
	pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	key, err := credential.NewConnectorKey(credential.ConnectorKeyConfig{Seed: seed, KeyID: hex.EncodeToString(pub), VPC: *vpc})
	if err != nil {
		fmt.Fprintln(os.Stderr, "tokenreuse:", err)
		return 2
	}
	cfg := masque.Config{Authority: *authority, Endpoint: *endpoint, VPC: *vpc, DialTimeout: 15 * time.Second}
	if *caFile != "" {
		pem, err := os.ReadFile(*caFile)
		if err != nil {
			fmt.Fprintln(os.Stderr, "tokenreuse: CA file:", err)
			return 2
		}
		cfg.RootCAs = x509.NewCertPool()
		cfg.RootCAs.AppendCertsFromPEM(pem)
	}
	host := *authority
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	sign := func() (string, error) {
		c, err := key.CredentialFor(context.Background(), host)
		if err != nil {
			return "", err
		}
		return string(c.(connect.BearerToken)), nil
	}
	h := masque.HTTP(*httpV)

	// try opens a session with token, holds it briefly and closes it. It
	// returns the refusal, if any, and its Retry-After.
	try := func(label, token string) (*masque.StatusError, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		t0 := time.Now()
		s, err := masque.Dial(ctx, cfg, h, token)
		ms := time.Since(t0).Milliseconds()
		if err == nil {
			fmt.Printf("%s: admitted over %s in %d ms, address %s\n", label, h, ms, s.Network().Address)
			time.Sleep(time.Second)
			_ = s.Close()
			return nil, nil
		}
		if se, ok := errors.AsType[*masque.StatusError](err); ok {
			fmt.Printf("%s: refused %d in %d ms, proxy_error=%q details=%q retry_after=%s\n",
				label, se.Code, ms, se.ProxyError, se.ProxyDetails, se.RetryAfter())
			return se, err
		}
		fmt.Printf("%s: failed in %d ms: %v\n", label, ms, err)
		return nil, err
	}
	// admit tries new tokens until one is admitted, waiting as asked, for
	// up to four tries: the gateway may still be releasing the last session.
	// It returns the token that was admitted.
	admit := func(label string) (string, bool) {
		for i := 0; i < 4; i++ {
			token, err := sign()
			if err != nil {
				fmt.Fprintln(os.Stderr, "tokenreuse:", err)
				return "", false
			}
			se, err := try(fmt.Sprintf("%s (try %d)", label, i+1), token)
			if err == nil {
				return token, true
			}
			wait := 2 * time.Second
			if se != nil && se.RetryAfter() > 0 {
				wait = se.RetryAfter()
			}
			time.Sleep(wait)
		}
		return "", false
	}

	used, ok := admit("first token")
	if !ok {
		return 1
	}
	time.Sleep(2 * time.Second)
	se, err := try("same token again", used)
	switch {
	case err == nil:
		fmt.Println("verdict: the gateway admitted a used token")
	case se != nil && se.Code == 503 && strings.Contains(se.ProxyDetails, "token_in_use"):
		fmt.Println("verdict: the gateway refused the used token (token_in_use)")
	default:
		fmt.Println("verdict: the repeat was refused for another reason")
	}
	wait := 2 * time.Second
	if se != nil && se.RetryAfter() > 0 {
		wait = se.RetryAfter()
	}
	time.Sleep(wait)
	if _, ok := admit("new token"); !ok {
		return 1
	}
	return 0
}
