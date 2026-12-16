//go:build harness

package dck1

import (
	"crypto/ed25519"
	"strings"
	"testing"
	"time"
)

func TestVectorVerifies(t *testing.T) {
	pub := vectorKey(t).Public().(ed25519.PublicKey)
	if err := Verify(vectorToken, pub, "tenant/vpc", "gateway.example.com", time.Unix(1798761600, 0)); err != nil {
		t.Fatal(err)
	}
}

func TestVerifierWindowAndBindings(t *testing.T) {
	k := vectorKey(t)
	now := time.Unix(1_800_000_000, 0)
	s := &Signer{Key: k, VPC: "ns/vpc", Aud: "gw.test", Now: func() time.Time { return now }}
	a, _ := s.Token()
	b, _ := s.Token()
	if a == b {
		t.Fatal("two tokens identical: nonce not fresh")
	}
	pub := k.Public().(ed25519.PublicKey)
	if err := Verify(a, pub, "ns/vpc", "gw.test", now); err != nil {
		t.Fatal(err)
	}
	// Default lifetime 120 s plus 60 s skew.
	if err := Verify(a, pub, "ns/vpc", "gw.test", now.Add(179*time.Second)); err != nil {
		t.Fatalf("inside window: %v", err)
	}
	if err := Verify(a, pub, "ns/vpc", "gw.test", now.Add(181*time.Second)); err == nil {
		t.Fatal("expired token accepted")
	}
	if err := Verify(a, pub, "other/vpc", "gw.test", now); err == nil {
		t.Fatal("wrong vpc accepted")
	}
	if err := Verify(a, pub, "ns/vpc", "other.test", now); err == nil {
		t.Fatal("wrong aud accepted")
	}
	// Tamper with the payload.
	parts := strings.Split(a, ".")
	bad := parts[0] + "." + parts[1][:len(parts[1])-2] + "AA." + parts[2]
	if err := Verify(bad, pub, "ns/vpc", "gw.test", now); err == nil {
		t.Fatal("tampered token accepted")
	}
	if _, err := (&Signer{Key: k, VPC: "ns/vpc", Aud: "gw.test", Lifetime: 301 * time.Second}).Token(); err == nil {
		t.Fatal("lifetime > 300 s accepted")
	}
}
