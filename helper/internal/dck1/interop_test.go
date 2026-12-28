//go:build harness

package dck1

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"testing"
	"time"

	"go.datum.net/connect-go"
	"go.datum.net/connect-go/credential"
)

// The helper signs with connect-go's Connector key; the test harness checks
// tokens with Verify. Both must agree on the format.
func TestVerifyAcceptsConnectGoTokens(t *testing.T) {
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = byte(i)
	}
	key := ed25519.NewKeyFromSeed(seed)
	pub := key.Public().(ed25519.PublicKey)
	ck, err := credential.NewConnectorKey(credential.ConnectorKeyConfig{
		Seed: seed, KeyID: hex.EncodeToString(pub), VPC: "ns/vpc"})
	if err != nil {
		t.Fatal(err)
	}
	c, err := ck.CredentialFor(context.Background(), "gw.example")
	if err != nil {
		t.Fatal(err)
	}
	tok := string(c.(connect.BearerToken))
	if err := Verify(tok, pub, "ns/vpc", "gw.example", time.Now()); err != nil {
		t.Fatalf("Verify refuses a connect-go token: %v", err)
	}
	if err := Verify(tok, pub, "ns/vpc", "other.example", time.Now()); err == nil {
		t.Fatal("Verify accepts a token for another gateway host")
	}
}
