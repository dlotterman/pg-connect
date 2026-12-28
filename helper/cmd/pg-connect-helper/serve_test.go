package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.datum.net/connect-go"
	"go.datum.net/connect-go/masque"

	"pg-connect/helper/internal/config"
)

func tokenOf(t *testing.T, src connect.CredentialSource) string {
	t.Helper()
	c, err := src.Credential(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	bt, ok := c.(connect.BearerToken)
	if !ok {
		t.Fatalf("credential is %T", c)
	}
	return string(bt)
}

func put(t *testing.T, p, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

// The grant file is re-read on every attempt (a rotated grant is picked up)
// and the file rules apply every time, not only at startup.
func TestGrantFileReReadAndGuarded(t *testing.T) {
	p := filepath.Join(t.TempDir(), "grant.json")
	put(t, p, `{"credential":"tok-one","vpc":"ns/vpc"}`, 0o600)
	cfg := &config.Config{GrantFile: p, VPC: "ns/vpc"}
	src, err := credentialSource(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := tokenOf(t, src); got != "tok-one" {
		t.Fatal(got)
	}
	put(t, p, "tok-two\n", 0o600) // a bare credential is valid too
	if got := tokenOf(t, src); got != "tok-two" {
		t.Fatalf("rotation not picked up: %q", got)
	}
	put(t, p, "tok-three", 0o644) // mode loosened after startup
	if _, err := src.Credential(context.Background()); err == nil || strings.Contains(err.Error(), "tok-three") {
		t.Fatalf("loose mode accepted or token echoed: %v", err)
	}
}

func TestGrantFileStartupChecks(t *testing.T) {
	d := t.TempDir()
	p := filepath.Join(d, "grant.json")
	put(t, p, `{"credential":"x","vpc":"other/vpc"}`, 0o600)
	if _, err := credentialSource(&config.Config{GrantFile: p, VPC: "ns/vpc"}); err == nil || strings.Contains(err.Error(), `"x"`) {
		t.Fatalf("grant for another vpc accepted: %v", err)
	}
	put(t, p, `{"vpc":"ns/vpc"}`, 0o600)
	if _, err := credentialSource(&config.Config{GrantFile: p, VPC: "ns/vpc"}); err == nil {
		t.Fatal("grant without credential accepted")
	}
	if _, err := credentialSource(&config.Config{GrantFile: filepath.Join(d, "missing"), VPC: "ns/vpc"}); err == nil {
		t.Fatal("missing grant accepted")
	}
}

// Key mode: connect-go's Connector key signs a fresh token for the gateway
// host on every attempt. internal/dck1's harness test checks that the test
// provider's verifier accepts it.
func TestKeyFileFreshTokenPerAttempt(t *testing.T) {
	p := filepath.Join(t.TempDir(), "key")
	put(t, p, strings.Repeat("ab", 32), 0o600)
	cfg := &config.Config{KeyFile: p, VPC: "ns/vpc", Authority: "GW.example:443"}
	src, err := credentialSource(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ks, ok := src.(connect.KeySource)
	if !ok {
		t.Fatalf("key mode source is %T, not a connect.KeySource", src)
	}
	token := func() string {
		c, err := ks.CredentialFor(context.Background(), "gw.example")
		if err != nil {
			t.Fatal(err)
		}
		return string(c.(connect.BearerToken))
	}
	a, b := token(), token()
	if a == b || !strings.HasPrefix(a, "dck1.") || !strings.HasPrefix(b, "dck1.") {
		t.Fatalf("tokens not fresh dck1 tokens:\n%s\n%s", a, b)
	}
	// A token names a gateway host, so an address as the authority is a
	// configuration error at start.
	_, err = connect.New(connect.Config{MASQUE: masque.Config{Authority: "[::1]:443", VPC: "ns/vpc"}, Credential: src})
	if !errors.Is(err, connect.ErrInvalidConfig) {
		t.Fatalf("IPv6 literal authority: %v", err)
	}
}
