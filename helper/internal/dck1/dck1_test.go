package dck1

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// Interoperability vector from galactic internal/edge/masque/authority/
// keytoken_test.go: seed 0x00..0x1f must give vectorToken byte for byte.
const (
	vectorPublicKey = "03a107bff3ce10be1d70dd18e74bc09967e4d6309ba50d5f1ddc8664125531b8"
	vectorPayload   = `{"key":"` + vectorPublicKey + `","vpc":"tenant/vpc","aud":"gateway.example.com",` +
		`"iat":1798761600,"exp":1798761900,"nonce":"AAECAwQFBgcICQoLDA0ODw"}`
	vectorToken = "dck1.eyJrZXkiOiIwM2ExMDdiZmYzY2UxMGJlMWQ3MGRkMThlNzRiYzA5OTY3ZTRkNjMwOWJhNTBkNWYxZGRjODY2NDEy" +
		"NTUzMWI4IiwidnBjIjoidGVuYW50L3ZwYyIsImF1ZCI6ImdhdGV3YXkuZXhhbXBsZS5jb20iLCJpYXQiOjE3OTg3NjE2MDAsImV4cCI6MTc5" +
		"ODc2MTkwMCwibm9uY2UiOiJBQUVDQXdRRkJnY0lDUW9MREEwT0R3In0.1TBwQ76HHWymcrDmHg3FeDXkHe369HGsFjrs4gC01zcuyOn4T2tz" +
		"b_ji6-fZ6NO-It4xHjVawODt9E8pk8L3DQ"
)

func vectorKey(t *testing.T) ed25519.PrivateKey {
	seed := make([]byte, 32)
	for i := range seed {
		seed[i] = byte(i)
	}
	k, err := KeyFromSeed(seed)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// The raw signing path reproduces the vector.
func TestVectorSignPayload(t *testing.T) {
	k := vectorKey(t)
	if got := hex.EncodeToString(k.Public().(ed25519.PublicKey)); got != vectorPublicKey {
		t.Fatalf("pubkey %s", got)
	}
	if got := SignPayload(k, []byte(vectorPayload)); got != vectorToken {
		t.Fatalf("token mismatch\n got %s\nwant %s", got, vectorToken)
	}
}

// The Signer (the path the helper uses) reproduces the same vector when fed
// the vector's clock, lifetime and nonce bytes: nonce "AAECAwQFBgcICQoLDA0ODw"
// is base64url of bytes 0x00..0x0f.
func TestVectorViaSigner(t *testing.T) {
	nonce := make([]byte, 16)
	for i := range nonce {
		nonce[i] = byte(i)
	}
	s := &Signer{Key: vectorKey(t), VPC: "tenant/vpc", Aud: "gateway.example.com",
		Lifetime: 300 * time.Second, Now: func() time.Time { return time.Unix(1798761600, 0) },
		Rand: bytes.NewReader(nonce)}
	got, err := s.Token()
	if err != nil {
		t.Fatal(err)
	}
	if got != vectorToken {
		t.Fatalf("token mismatch\n got %s\nwant %s", got, vectorToken)
	}
}

func TestFreshTokensAndLifetime(t *testing.T) {
	k := vectorKey(t)
	now := time.Unix(1_800_000_000, 0)
	s := &Signer{Key: k, VPC: "ns/vpc", Aud: "gw.test", Now: func() time.Time { return now }}
	a, _ := s.Token()
	b, _ := s.Token()
	if a == b {
		t.Fatal("two tokens identical: nonce not fresh")
	}
	// Default lifetime is 120 s from iat = now.
	p, _, _ := strings.Cut(strings.TrimPrefix(a, Prefix), ".")
	raw, err := enc.DecodeString(p)
	if err != nil {
		t.Fatal(err)
	}
	var c claims
	if err := json.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	if c.IAT != now.Unix() || c.Exp-c.IAT != 120 || c.VPC != "ns/vpc" || c.Aud != "gw.test" {
		t.Fatalf("claims %+v", c)
	}
	if _, err := (&Signer{Key: k, VPC: "ns/vpc", Aud: "gw.test", Lifetime: 301 * time.Second}).Token(); err == nil {
		t.Fatal("lifetime > 300 s accepted")
	}
	for _, aud := range []string{"GW.test", "gw.test:443", "", "[::1]"} {
		if _, err := (&Signer{Key: k, VPC: "ns/vpc", Aud: aud}).Token(); err == nil {
			t.Errorf("aud %q accepted", aud)
		}
	}
}

func TestAud(t *testing.T) {
	for in, want := range map[string]string{"GW.Test:443": "gw.test", "127.0.0.1:4433": "127.0.0.1", "gw.test": "gw.test"} {
		if got, err := AudFromAuthority(in); err != nil || got != want {
			t.Errorf("%q -> %q, %v", in, got, err)
		}
	}
	if _, err := AudFromAuthority("[::1]:443"); err == nil {
		t.Error("IPv6 literal accepted")
	}
}
