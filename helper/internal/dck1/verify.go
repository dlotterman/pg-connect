//go:build harness

package dck1

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Verify is the gateway-side check, for the test harness only (build tag harness; not in the production binary) (a stand-in
// for galactic's authority, which masquetest lacks). It follows the format
// notes: size limit, exact member set, lifetime, nonce length, signature,
// time window iat-60s <= now < exp+60s, vpc and aud equality. It does not
// replay-check nonces, matching the real authority.
func Verify(token string, pub ed25519.PublicKey, vpc, host string, now time.Time) error {
	if len(token) > MaxTokenLen {
		return errors.New("token too long")
	}
	rest, ok := strings.CutPrefix(token, Prefix)
	if !ok {
		return errors.New("not a dck1 token")
	}
	p, sig, ok := strings.Cut(rest, ".")
	if !ok || p == "" || sig == "" {
		return errors.New("not dck1.<P>.<S>")
	}
	payload, err := enc.Strict().DecodeString(p)
	if err != nil {
		return fmt.Errorf("payload encoding: %w", err)
	}
	sigb, err := enc.Strict().DecodeString(sig)
	if err != nil || len(sigb) != ed25519.SignatureSize {
		return errors.New("bad signature encoding")
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.DisallowUnknownFields()
	var c claims
	if err := dec.Decode(&c); err != nil {
		return fmt.Errorf("payload: %w", err)
	}
	if dec.More() {
		return errors.New("trailing payload")
	}
	if c.Key != hex.EncodeToString(pub) {
		return errors.New("key is not the allowed key")
	}
	if !ed25519.Verify(pub, []byte(Prefix+p), sigb) {
		return errors.New("signature does not verify")
	}
	if n, err := enc.Strict().DecodeString(c.Nonce); err != nil || len(n) < 16 || len(n) > 64 {
		return errors.New("bad nonce")
	}
	if life := c.Exp - c.IAT; life <= 0 || life > int64(MaxLifetime/time.Second) {
		return errors.New("bad lifetime")
	}
	skew := int64(Skew / time.Second)
	if u := now.Unix(); c.IAT > u+skew {
		return errors.New("not yet valid")
	} else if u >= c.Exp+skew {
		return errors.New("expired")
	}
	if c.VPC != vpc {
		return errors.New("token is for another VPC")
	}
	if c.Aud != host {
		return errors.New("token is for another gateway")
	}
	return nil
}
