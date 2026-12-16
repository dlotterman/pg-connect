// Package dck1 signs (and, for tests, verifies) Datum Connect "dck1" key
// tokens: `dck1.<P>.<S>`, P = base64url(JSON claims), S = base64url(Ed25519
// signature over the ASCII bytes "dck1."+P).
//
// Written from the format description in docs/review-response.md section 4,
// and checked against the interoperability vector published in galactic's
// keytoken_test.go (see dck1_test.go). No galactic code is copied: that code
// is AGPL-3.0.
package dck1

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

const (
	Prefix          = "dck1."
	DefaultLifetime = 120 * time.Second // what Connect's daemon uses
	MaxLifetime     = 300 * time.Second
	Skew            = 60 * time.Second
	MaxTokenLen     = 2048
)

var enc = base64.RawURLEncoding

// claims has its members in the order the vector uses; the signature covers
// P as sent, so order is free for the verifier but we keep it stable.
type claims struct {
	Key   string `json:"key"`
	VPC   string `json:"vpc"`
	Aud   string `json:"aud"`
	IAT   int64  `json:"iat"`
	Exp   int64  `json:"exp"`
	Nonce string `json:"nonce"`
}

// Signer mints tokens for one key, VPC and gateway host.
type Signer struct {
	Key      ed25519.PrivateKey
	VPC      string        // the galactic-vpc header value, namespace/name
	Aud      string        // gateway host: lowercase, no port, no IPv6 literal
	Lifetime time.Duration // zero means DefaultLifetime
	Now      func() time.Time
	Rand     io.Reader // nil means crypto/rand
}

// KeyFromSeed returns the Ed25519 key for a 32-byte seed.
func KeyFromSeed(seed []byte) (ed25519.PrivateKey, error) {
	if len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("dck1: seed is %d bytes, want %d", len(seed), ed25519.SeedSize)
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// AudFromAuthority derives the aud claim from a :authority: the host without
// port, lowercased. IPv6 literals are refused, as the format forbids them.
func AudFromAuthority(authority string) (string, error) {
	host := authority
	if strings.HasPrefix(host, "[") {
		return "", errors.New("dck1: aud cannot be an IPv6 literal")
	}
	if i := strings.LastIndex(host, ":"); i >= 0 {
		host = host[:i]
	}
	host = strings.ToLower(host)
	if host == "" || strings.ContainsAny(host, ":/[]") {
		return "", fmt.Errorf("dck1: bad authority %q", authority)
	}
	return host, nil
}

// Token returns a fresh token: new nonce, iat = now, exp = iat + lifetime.
func (s *Signer) Token() (string, error) {
	life := s.Lifetime
	if life == 0 {
		life = DefaultLifetime
	}
	if life <= 0 || life > MaxLifetime {
		return "", fmt.Errorf("dck1: lifetime %v not in (0, %v]", life, MaxLifetime)
	}
	if s.Aud != strings.ToLower(s.Aud) || strings.ContainsAny(s.Aud, ":/[]") || s.Aud == "" {
		return "", errors.New("dck1: aud must be a lowercase hostname without port")
	}
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	r := s.Rand
	if r == nil {
		r = rand.Reader
	}
	nonce := make([]byte, 16)
	if _, err := io.ReadFull(r, nonce); err != nil {
		return "", err
	}
	iat := now().Unix()
	pub := s.Key.Public().(ed25519.PublicKey)
	payload, err := json.Marshal(claims{
		Key: hex.EncodeToString(pub), VPC: s.VPC, Aud: s.Aud,
		IAT: iat, Exp: iat + int64(life/time.Second), Nonce: enc.EncodeToString(nonce),
	})
	if err != nil {
		return "", err
	}
	return SignPayload(s.Key, payload), nil
}

// SignPayload signs an already-encoded claims object. Exposed for the vector.
func SignPayload(key ed25519.PrivateKey, payload []byte) string {
	signed := Prefix + enc.EncodeToString(payload)
	return signed + "." + enc.EncodeToString(ed25519.Sign(key, []byte(signed)))
}
