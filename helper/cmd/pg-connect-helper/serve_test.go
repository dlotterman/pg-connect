package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.datum.net/connect-go"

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

// Key mode: every attempt signs a fresh token.
func TestKeyFileFreshTokenPerAttempt(t *testing.T) {
	p := filepath.Join(t.TempDir(), "key")
	put(t, p, strings.Repeat("ab", 32), 0o600)
	src, err := credentialSource(&config.Config{KeyFile: p, VPC: "ns/vpc", Authority: "GW.example:443"})
	if err != nil {
		t.Fatal(err)
	}
	a, b := tokenOf(t, src), tokenOf(t, src)
	if a == b || !strings.HasPrefix(a, "dck1.") || !strings.HasPrefix(b, "dck1.") {
		t.Fatalf("tokens not fresh dck1 tokens:\n%s\n%s", a, b)
	}
	if _, err := credentialSource(&config.Config{KeyFile: p, VPC: "ns/vpc", Authority: "[::1]:443"}); err == nil {
		t.Fatal("IPv6 literal authority accepted (aud cannot be one)")
	}
}
