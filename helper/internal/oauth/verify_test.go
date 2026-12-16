//go:build testhooks

package oauth

import (
	"bytes"
	"context"
	"encoding/base64"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"pg-connect/helper/test/fakeissuer"
)

const testAud = "pg-connect-test-db"

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type env struct {
	t    *testing.T
	is   *fakeissuer.Issuer
	v    *Verifier
	clk  *clock
	logs *bytes.Buffer
	lw   *lockedWriter
	rs   *fakeissuer.Key
	es   *fakeissuer.Key
}

func newEnv(t *testing.T, claim string) *env {
	t.Helper()
	is, err := fakeissuer.Start(fakeissuer.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(is.Close)
	e := &env{t: t, is: is, clk: &clock{t: time.Now()}, logs: &bytes.Buffer{}}
	e.lw = &lockedWriter{w: e.logs}
	e.rs, _ = is.AddKey("rs1", "RS256")
	e.es, _ = is.AddKey("es1", "ES256")
	e.v, err = New(Config{Issuer: is.URL, Audience: testAud, IdentityClaim: claim, RootCAs: is.CAPool(),
		Log: slog.New(slog.NewTextHandler(e.lw, &slog.HandlerOptions{Level: slog.LevelDebug})), Now: e.clk.Now})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

type lockedWriter struct {
	mu sync.Mutex
	w  *bytes.Buffer
}

func (l *lockedWriter) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.w.String() }

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func (e *env) mint(k *fakeissuer.Key, over map[string]any) string {
	return e.is.MintDefault(k, testAud, e.clk.Now(), over)
}

func (e *env) verify(tok string) (Result, string) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	r, err := e.v.Verify(ctx, tok)
	if err != nil {
		return r, ReasonOf(err)
	}
	return r, ""
}

func (e *env) ok(tok, wantID string) {
	e.t.Helper()
	r, reason := e.verify(tok)
	if reason != "" || r.AuthnID != wantID {
		e.t.Fatalf("want accepted as %q, got id=%q reason=%q", wantID, r.AuthnID, reason)
	}
}

func (e *env) rej(tok, want string) {
	e.t.Helper()
	r, reason := e.verify(tok)
	if reason != want {
		e.t.Fatalf("want reject %q, got reason=%q id=%q", want, reason, r.AuthnID)
	}
}

func TestValidRS256AndES256(t *testing.T) {
	e := newEnv(t, "email")
	e.ok(e.mint(e.rs, nil), "alice@example.test")
	e.ok(e.mint(e.es, nil), "alice@example.test")
	r, _ := e.verify(e.mint(e.rs, map[string]any{"jti": "abc"}))
	if len(r.JTIHash) != 8 || strings.Contains(r.JTIHash, "abc") {
		t.Fatalf("jti hash %q", r.JTIHash)
	}
}

func TestIdentityClaimSub(t *testing.T) {
	e := newEnv(t, "sub")
	e.ok(e.mint(e.rs, nil), "user-123")
	e.rej(e.mint(e.rs, map[string]any{"sub": nil}), ReasonNoIdentity)
}

func TestTamperedSignature(t *testing.T) {
	e := newEnv(t, "email")
	for _, k := range []*fakeissuer.Key{e.rs, e.es} {
		tok, _ := fakeissuer.Mint{Key: k, Claims: fakeissuer.DefaultClaims(e.is.URL, testAud, e.clk.Now()), Tamper: true}.Token()
		e.rej(tok, ReasonBadSignature)
	}
	// A tampered payload keeps the old signature.
	good := e.mint(e.rs, nil)
	parts := strings.Split(good, ".")
	evil := base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"` + e.is.URL + `","aud":"` + testAud + `","email":"root@example.test","exp":` + "99999999999" + `}`))
	e.rej(parts[0]+"."+evil+"."+parts[2], ReasonBadSignature)
}

func TestAlgNone(t *testing.T) {
	e := newEnv(t, "email")
	tok, _ := fakeissuer.Mint{Kid: "rs1", Alg: "none", Claims: fakeissuer.DefaultClaims(e.is.URL, testAud, e.clk.Now())}.Token()
	if !strings.HasSuffix(tok, ".") {
		t.Fatalf("an alg:none token has an empty signature: %s", tok)
	}
	e.rej(tok, ReasonUnsupportedAlg)
	// Case variants and a "none" token that carries a signature.
	for _, alg := range []string{"None", "NONE", "nOnE"} {
		h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"` + alg + `","kid":"rs1"}`))
		e.rej(h+"."+strings.Split(tok, ".")[1]+".", ReasonUnsupportedAlg)
		e.rej(h+"."+strings.Split(tok, ".")[1]+".QUJD", ReasonUnsupportedAlg)
	}
}

func TestHS256WithPublicKeyConfusion(t *testing.T) {
	e := newEnv(t, "email")
	e.ok(e.mint(e.rs, nil), "alice@example.test") // loads the keys
	for _, k := range []*fakeissuer.Key{e.rs, e.es} {
		for _, secret := range [][]byte{k.PublicKeyPEM(), []byte("x")} {
			for _, alg := range []string{"HS256"} {
				tok, err := fakeissuer.Mint{Alg: alg, Kid: k.KID, HMAC: secret, Claims: fakeissuer.DefaultClaims(e.is.URL, testAud, e.clk.Now())}.Token()
				if err != nil {
					t.Fatal(err)
				}
				e.rej(tok, ReasonUnsupportedAlg)
			}
		}
	}
	// Header-only attacks: HS384/HS512/PS256/EdDSA/RS384.
	for _, alg := range []string{"HS384", "HS512", "PS256", "EdDSA", "RS384", "ES384", ""} {
		h := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"` + alg + `","kid":"rs1"}`))
		p := base64.RawURLEncoding.EncodeToString([]byte(`{}`))
		e.rej(h+"."+p+".AAAA", ReasonUnsupportedAlg)
	}
}

func TestKeyTypeAlgMismatch(t *testing.T) {
	e := newEnv(t, "email")
	// RS256-signed, but kid names the EC key; ES256 header, kid names the RSA key.
	tok, _ := fakeissuer.Mint{Key: e.rs, Kid: "es1", Claims: fakeissuer.DefaultClaims(e.is.URL, testAud, e.clk.Now())}.Token()
	e.rej(tok, ReasonKeyMismatch)
	tok, _ = fakeissuer.Mint{Key: e.es, Kid: "rs1", Claims: fakeissuer.DefaultClaims(e.is.URL, testAud, e.clk.Now())}.Token()
	e.rej(tok, ReasonKeyMismatch)
}

func TestIssuerAndAudience(t *testing.T) {
	e := newEnv(t, "email")
	e.rej(e.mint(e.rs, map[string]any{"iss": e.is.URL + "/"}), ReasonIssuer)
	e.rej(e.mint(e.rs, map[string]any{"iss": "https://evil.example"}), ReasonIssuer)
	e.rej(e.mint(e.rs, map[string]any{"iss": nil}), ReasonIssuer)
	e.rej(e.mint(e.rs, map[string]any{"aud": "someone-else"}), ReasonAudience)
	e.rej(e.mint(e.rs, map[string]any{"aud": []string{"a", "b"}}), ReasonAudience)
	e.rej(e.mint(e.rs, map[string]any{"aud": nil}), ReasonAudience)
	e.rej(e.mint(e.rs, map[string]any{"aud": 7}), ReasonAudience)
	e.rej(e.mint(e.rs, map[string]any{"aud": testAud + "x"}), ReasonAudience) // no prefix matching
	e.ok(e.mint(e.rs, map[string]any{"aud": testAud}), "alice@example.test")
	e.ok(e.mint(e.rs, map[string]any{"aud": []string{"x", testAud}}), "alice@example.test")
}

func TestTimeClaimsAndSkew(t *testing.T) {
	e := newEnv(t, "email")
	now := e.clk.Now()
	at := func(d time.Duration) int64 { return now.Add(d).Unix() }
	e.ok(e.mint(e.rs, map[string]any{"exp": at(-30 * time.Second)}), "alice@example.test")
	e.ok(e.mint(e.rs, map[string]any{"exp": at(-58 * time.Second)}), "alice@example.test")
	e.rej(e.mint(e.rs, map[string]any{"exp": at(-62 * time.Second)}), ReasonExpired)
	e.rej(e.mint(e.rs, map[string]any{"exp": at(-time.Hour)}), ReasonExpired)
	e.rej(e.mint(e.rs, map[string]any{"exp": nil}), ReasonBadClaims)
	e.rej(e.mint(e.rs, map[string]any{"exp": "soon"}), ReasonBadClaims)
	e.ok(e.mint(e.rs, map[string]any{"nbf": at(30 * time.Second)}), "alice@example.test")
	e.rej(e.mint(e.rs, map[string]any{"nbf": at(2 * time.Minute)}), ReasonNotYetValid)
	e.ok(e.mint(e.rs, map[string]any{"iat": at(30 * time.Second)}), "alice@example.test")
	e.rej(e.mint(e.rs, map[string]any{"iat": at(2 * time.Minute)}), ReasonNotYetValid)
	e.ok(e.mint(e.rs, map[string]any{"nbf": nil, "iat": nil}), "alice@example.test") // both optional
	e.ok(e.mint(e.rs, map[string]any{"exp": float64(now.Add(time.Hour).Unix()) + 0.5}), "alice@example.test")
	// Time moves: a token valid now is expired after exp + skew.
	tok := e.mint(e.rs, map[string]any{"exp": at(10 * time.Second)})
	e.ok(tok, "alice@example.test")
	e.clk.Add(69 * time.Second)
	e.ok(tok, "alice@example.test")
	e.clk.Add(2 * time.Second)
	e.rej(tok, ReasonExpired)
}

func TestIdentityClaimRules(t *testing.T) {
	e := newEnv(t, "email")
	e.rej(e.mint(e.rs, map[string]any{"email": nil}), ReasonNoIdentity)
	e.rej(e.mint(e.rs, map[string]any{"email": ""}), ReasonNoIdentity)
	e.rej(e.mint(e.rs, map[string]any{"email": 42}), ReasonNoIdentity)
	e.rej(e.mint(e.rs, map[string]any{"email": []string{"a@b"}}), ReasonNoIdentity)
	e.rej(e.mint(e.rs, map[string]any{"email": "a\nb@example.test"}), ReasonNoIdentity)
	e.rej(e.mint(e.rs, map[string]any{"email": " a@example.test"}), ReasonNoIdentity)
	e.rej(e.mint(e.rs, map[string]any{"email": strings.Repeat("a", 600) + "@example.test"}), ReasonNoIdentity)
	e.rej(e.mint(e.rs, map[string]any{"email_verified": false}), ReasonUnverified)
	e.rej(e.mint(e.rs, map[string]any{"email_verified": "false"}), ReasonUnverified)
	e.ok(e.mint(e.rs, map[string]any{"email_verified": true}), "alice@example.test")
	e.ok(e.mint(e.rs, map[string]any{"email": "ünï+x&y@example.test"}), "ünï+x&y@example.test")
}

func TestMalformedOversizedAndJWE(t *testing.T) {
	e := newEnv(t, "email")
	good := e.mint(e.rs, nil)
	e.rej("", ReasonMalformed)
	e.rej("abc", ReasonMalformed)
	e.rej("a.b", ReasonMalformed)
	e.rej("a.b.c.d", ReasonMalformed)
	e.rej(good+".extra", ReasonMalformed)
	e.rej("a.b.c.d.e", ReasonJWE) // 5-part compact JWE
	jweHdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RSA-OAEP","enc":"A128GCM"}`))
	e.rej(jweHdr+".a.b.c.d", ReasonJWE)
	e.rej(jweHdr+"."+strings.Split(good, ".")[1]+".x", ReasonJWE) // enc in a 3-part token
	e.rej(strings.Repeat("a", MaxTokenBytes+1), ReasonTooLarge)
	e.rej("a b.c.d", ReasonMalformed)
	e.rej("a\n.b.c", ReasonMalformed)
	e.rej("!!!.b.c", ReasonMalformed)
	e.rej(base64.RawURLEncoding.EncodeToString([]byte("not json"))+".e30.AAAA", ReasonMalformed)
	// 16 KiB exactly passes the size gate (and fails later for another reason).
	_, reason := e.verify(strings.Repeat("a", MaxTokenBytes))
	if reason == ReasonTooLarge {
		t.Fatal("exactly 16 KiB must not be 'too large'")
	}
	// No kid.
	tok, _ := fakeissuer.Mint{Key: e.rs, Kid: "-", Claims: fakeissuer.DefaultClaims(e.is.URL, testAud, e.clk.Now())}.Token()
	e.rej(tok, ReasonMissingKID)
	// Extra header the verifier must not honour: embedded jwk / jku.
	tok, _ = fakeissuer.Mint{Key: e.rs, Header: map[string]any{"jku": "https://evil.example/keys"}, Claims: fakeissuer.DefaultClaims(e.is.URL, testAud, e.clk.Now())}.Token()
	e.ok(tok, "alice@example.test") // ignored, not followed
	tok, _ = fakeissuer.Mint{Key: e.rs, Header: map[string]any{"crit": []string{"exp"}}, Claims: fakeissuer.DefaultClaims(e.is.URL, testAud, e.clk.Now())}.Token()
	e.rej(tok, ReasonMalformed) // unknown critical header
}

func TestUnknownKIDRefreshAndRateLimit(t *testing.T) {
	e := newEnv(t, "email")
	e.ok(e.mint(e.rs, nil), "alice@example.test")
	if e.is.JWKS.Load() != 1 {
		t.Fatalf("jwks fetches %d", e.is.JWKS.Load())
	}
	// A key published right after the first load is still inside the 30 s window.
	k2, _ := e.is.AddKey("rs2", "RS256")
	e.rej(e.mint(k2, nil), ReasonUnknownKID)
	if e.is.JWKS.Load() != 1 {
		t.Fatalf("refetched inside the rate-limit window: %d", e.is.JWKS.Load())
	}
	// Later: unknown kid -> one refresh -> OK.
	e.clk.Add(31 * time.Second)
	e.ok(e.mint(k2, nil), "alice@example.test")
	if e.is.JWKS.Load() != 2 {
		t.Fatalf("want exactly one refresh for the unknown kid, got %d fetches", e.is.JWKS.Load())
	}
	// Within 30 s a second unknown kid must NOT refetch: a flood of random kids costs nothing.
	k3, _ := e.is.AddKey("rs3", "RS256")
	for range 5 {
		e.rej(e.mint(k3, nil), ReasonUnknownKID)
	}
	if e.is.JWKS.Load() != 2 || e.is.Discovery.Load() != 2 {
		t.Fatalf("rate limit broken: %d jwks / %d discovery fetches", e.is.JWKS.Load(), e.is.Discovery.Load())
	}
	// Known kids are unaffected while rate-limited.
	e.ok(e.mint(e.rs, nil), "alice@example.test")
	// After 30 s the refresh is allowed again and finds rs3.
	e.clk.Add(31 * time.Second)
	e.ok(e.mint(k3, nil), "alice@example.test")
	if e.is.JWKS.Load() != 3 {
		t.Fatalf("want a refresh after the interval, got %d", e.is.JWKS.Load())
	}
	// A kid that does not exist: exactly one refresh per interval.
	bogus, _ := fakeissuer.Mint{Key: e.rs, Kid: "nope", Claims: fakeissuer.DefaultClaims(e.is.URL, testAud, e.clk.Now())}.Token()
	e.clk.Add(31 * time.Second)
	for range 4 {
		e.rej(bogus, ReasonUnknownKID)
	}
	if e.is.JWKS.Load() != 4 {
		t.Fatalf("want one refresh for the bogus kid, got %d", e.is.JWKS.Load())
	}
}

func TestKeyRotation(t *testing.T) {
	e := newEnv(t, "email")
	oldTok := e.mint(e.rs, nil)
	e.ok(oldTok, "alice@example.test")
	// Rotate: new key published, old one withdrawn.
	e.is.RemoveKey("rs1")
	nk, _ := e.is.AddKey("rs-new", "RS256")
	e.clk.Add(31 * time.Second)
	e.ok(e.mint(nk, nil), "alice@example.test") // unknown kid -> refresh
	// The old key is gone from the issuer's set; the refresh replaced the cache.
	e.rej(oldTok, ReasonUnknownKID)
}

func TestTTLAndStaleKeys(t *testing.T) {
	e := newEnv(t, "email")
	e.is.SetCacheControl("max-age=3600")
	tok := e.mint(e.rs, nil)
	e.ok(tok, "alice@example.test")
	// Within the TTL the cache serves without refetching.
	e.clk.Add(30 * time.Minute)
	e.ok(e.mint(e.rs, nil), "alice@example.test")
	if e.is.JWKS.Load() != 1 {
		t.Fatalf("refetched inside the TTL: %d", e.is.JWKS.Load())
	}
	// Past the TTL a request refreshes (the key was withdrawn at the issuer: rejected).
	e.is.RemoveKey("rs1")
	e.is.AddKey("rs9", "RS256")
	e.clk.Add(40 * time.Minute)
	e.rej(e.mint(e.rs, nil), ReasonUnknownKID)
	// Issuer outage: known keys from the last good fetch still serve for MaxStale.
	e2 := newEnv(t, "email")
	e2.ok(e2.mint(e2.rs, nil), "alice@example.test")
	e2.is.SetStatus(503)
	e2.clk.Add(2 * time.Hour) // TTL (1h) over, issuer down
	e2.ok(e2.mint(e2.rs, nil), "alice@example.test")
	e2.clk.Add(MaxStale) // too old to trust at all
	e2.rej(e2.mint(e2.rs, nil), ReasonKeysUnavailable)
}

func TestDiscoveryProblems(t *testing.T) {
	e := newEnv(t, "email")
	e.is.SetDiscoveryIssuer("https://someone.else")
	e.rej(e.mint(e.rs, nil), ReasonKeysUnavailable)
	e.is.SetDiscoveryIssuer("")
	e.clk.Add(time.Minute)
	e.is.SetJWKSURI("ftp://nope/keys")
	e.rej(e.mint(e.rs, nil), ReasonKeysUnavailable)
	e.clk.Add(time.Minute)
	e.is.SetJWKSURI("")
	e.is.SetStatus(500)
	e.rej(e.mint(e.rs, nil), ReasonKeysUnavailable)
	// Never-loaded + failing issuer: requests inside the rate limit do not hammer it.
	before := e.is.Discovery.Load()
	for range 5 {
		e.rej(e.mint(e.rs, nil), ReasonKeysUnavailable)
	}
	if e.is.Discovery.Load() != before {
		t.Fatalf("hammered a failing issuer: %d -> %d", before, e.is.Discovery.Load())
	}
	e.is.SetStatus(0)
	e.clk.Add(time.Minute)
	e.ok(e.mint(e.rs, nil), "alice@example.test") // recovers
}

func TestUntrustedTLS(t *testing.T) {
	is, _ := fakeissuer.Start(fakeissuer.Options{})
	defer is.Close()
	k, _ := is.AddKey("k", "RS256")
	// No CA configured: the test CA is not a system root, so the fetch must fail.
	v, _ := New(Config{Issuer: is.URL, Audience: testAud})
	_, err := v.Verify(context.Background(), is.MintDefault(k, testAud, time.Now(), nil))
	if ReasonOf(err) != ReasonKeysUnavailable {
		t.Fatalf("untrusted issuer certificate accepted: %v", err)
	}
}

func TestHTTPAllowedOnlyInTestBuild(t *testing.T) {
	if err := ValidateIssuer("http://127.0.0.1:1"); err != nil {
		t.Fatalf("the testhooks build must allow http: %v", err)
	}
	for _, bad := range []string{"", "ftp://x", "https://", "https://u@x", "https://x?q=1", "https://x#f", "https:///x", "https://x y"} {
		if ValidateIssuer(bad) == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestTTLClamp(t *testing.T) {
	for cc, want := range map[string]time.Duration{
		"max-age=1": MinTTL, "max-age=0": MinTTL, "max-age=600": 10 * time.Minute, "public, max-age=7200": 2 * time.Hour,
		"max-age=999999999": MaxTTL, "max-age=86400": MaxTTL, "no-store": DefaultTTL, "": DefaultTTL, "max-age=x": DefaultTTL,
		"MAX-AGE=3600, must-revalidate": time.Hour, "max-age=-5": DefaultTTL,
	} {
		if got := ttlFrom(cc); got != want {
			t.Errorf("%q: got %v want %v", cc, got, want)
		}
	}
}

func TestBackgroundRefresh(t *testing.T) {
	e := newEnv(t, "email")
	e.is.SetCacheControl("max-age=600")
	var mu sync.Mutex
	var sleeps []time.Duration
	stop := make(chan struct{})
	round := make(chan struct{})
	gate := make(chan struct{})
	cfg := e.v.cfg
	cfg.Sleep = func(d time.Duration, s <-chan struct{}) bool {
		mu.Lock()
		sleeps = append(sleeps, d)
		mu.Unlock()
		round <- struct{}{} // a fetch has completed; the loop is about to sleep d
		select {
		case <-gate:
			e.clk.Add(d)
			return true
		case <-s:
			return false
		}
	}
	v, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	v.Start(stop)
	<-round // first fetch done, about to sleep 3/4 of 10 minutes
	e.is.AddKey("rs-bg", "RS256")
	gate <- struct{}{}
	<-round // second fetch done (it picked up rs-bg)
	close(stop)
	mu.Lock()
	defer mu.Unlock()
	if sleeps[0] != 450*time.Second {
		t.Fatalf("first sleep %v, want 450s (3/4 of the 600s TTL)", sleeps[0])
	}
	if e.is.JWKS.Load() < 2 {
		t.Fatalf("background refresh did not fetch: %d", e.is.JWKS.Load())
	}
	k, _ := e.is.Key("rs-bg")
	ctx := context.Background()
	if _, err := v.Verify(ctx, e.mint(k, nil)); err != nil {
		t.Fatalf("key from the background refresh not usable: %v", err)
	}
	if got := e.is.JWKS.Load(); got != 2 && got != 3 {
		t.Fatalf("unexpected fetch count %d", got)
	}
}

func TestProxyEnvironmentIsHonoured(t *testing.T) {
	// issuer.test is not loopback, so ProxyFromEnvironment sends it to the
	// proxy set in TestMain, which tunnels to the real fake issuer.
	is, err := fakeissuer.Start(fakeissuer.Options{Hosts: []string{"issuer.test"}, Issuer: "https://issuer.test:8443"})
	if err != nil {
		t.Fatal(err)
	}
	defer is.Close()
	proxyMu.Lock()
	proxyTargets["issuer.test:8443"] = is.Addr()
	proxyConnects = nil
	proxyMu.Unlock()
	k, _ := is.AddKey("k", "ES256")
	v, _ := New(Config{Issuer: is.URL, Audience: testAud, RootCAs: is.CAPool()})
	if _, err := v.Verify(context.Background(), is.MintDefault(k, testAud, time.Now(), nil)); err != nil {
		t.Fatalf("verify through the proxy: %v", err)
	}
	proxyMu.Lock()
	defer proxyMu.Unlock()
	if len(proxyConnects) == 0 || proxyConnects[0] != "issuer.test:8443" {
		t.Fatalf("the proxy did not see a CONNECT for the issuer: %v", proxyConnects)
	}
}
