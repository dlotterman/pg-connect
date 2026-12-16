//go:build !testhooks

package oauth

import "testing"

// Production builds accept https issuers only.
func TestProductionRefusesHTTP(t *testing.T) {
	for _, bad := range []string{"http://auth.example", "http://127.0.0.1:8080", "HTTP://x"} {
		if ValidateIssuer(bad) == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if err := ValidateIssuer("https://auth.example"); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Config{Issuer: "http://127.0.0.1:1", Audience: "a"}); err == nil {
		t.Fatal("New accepted an http issuer")
	}
}
