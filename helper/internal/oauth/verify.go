package oauth

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	jose "github.com/go-jose/go-jose/v4"
)

// Limits and timing (docs/helper-contract.md "OAuth verification").
const (
	MaxTokenBytes    = 16 * 1024
	MaxIdentityBytes = 512
	ClockSkew        = 60 * time.Second
	MinKeyRefresh    = 30 * time.Second // unknown-kid refresh rate limit
	MinTTL           = 5 * time.Minute  // Cache-Control max-age clamp
	MaxTTL           = 24 * time.Hour
	DefaultTTL       = 15 * time.Minute // no usable max-age
	MaxStale         = 24 * time.Hour   // keys older than this are never used
	FetchTimeout     = 10 * time.Second
	minRSABits       = 2048
)

// Reject reasons. They are fixed strings and travel to PostgreSQL's log, so
// they must never contain anything taken from the token.
const (
	ReasonMalformed       = "malformed_token"
	ReasonTooLarge        = "token_too_large"
	ReasonJWE             = "jwe_not_supported"
	ReasonUnsupportedAlg  = "unsupported_alg"
	ReasonMissingKID      = "missing_kid"
	ReasonUnknownKID      = "unknown_kid"
	ReasonKeyMismatch     = "key_alg_mismatch"
	ReasonBadSignature    = "bad_signature"
	ReasonKeysUnavailable = "jwks_unavailable"
	ReasonBadClaims       = "bad_claims"
	ReasonIssuer          = "issuer_mismatch"
	ReasonAudience        = "audience_mismatch"
	ReasonExpired         = "expired"
	ReasonNotYetValid     = "not_yet_valid"
	ReasonNoIdentity      = "missing_identity_claim"
	ReasonUnverified      = "email_not_verified"
	// Protocol-level reasons used by the socket server.
	ReasonBadRequest   = "bad_request"
	ReasonRequestLarge = "request_too_large"
	ReasonBusy         = "busy"
	ReasonInternal     = "internal_error"
)

// Reject is a verification failure with a fixed reason string.
type Reject struct{ Reason string }

func (r *Reject) Error() string { return r.Reason }

func reject(reason string) error { return &Reject{Reason: reason} }

// ReasonOf returns the reason of an error from Verify.
func ReasonOf(err error) string {
	var r *Reject
	if errors.As(err, &r) {
		return r.Reason
	}
	return ReasonInternal
}

// Config configures a Verifier.
type Config struct {
	Issuer        string // exact iss; https only (http in testhooks builds)
	Audience      string // required
	IdentityClaim string // "email" (default) or "sub"
	RootCAs       *x509.CertPool
	Log           *slog.Logger

	// Test seams; zero values are the production behaviour.
	Now        func() time.Time
	HTTPClient *http.Client
	Sleep      func(d time.Duration, stop <-chan struct{}) bool // false when stopped
}

// ValidateIssuer checks an issuer URL: https (or http in testhooks builds),
// a host, and no userinfo, query or fragment.
func ValidateIssuer(s string) error {
	u, err := url.Parse(s)
	if err != nil {
		return errors.New("not a URL")
	}
	if !(u.Scheme == "https" || (allowHTTP && u.Scheme == "http")) {
		return errors.New("the issuer must be an https URL")
	}
	if u.Host == "" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(s, " \t\r\n#?") {
		return errors.New("want https://host[:port][/path] with no userinfo, query or fragment")
	}
	return nil
}

// ValidateIdentityClaim accepts the claims the contract allows.
func ValidateIdentityClaim(s string) error {
	if s != "email" && s != "sub" {
		return errors.New("want email or sub")
	}
	return nil
}

// Verifier verifies tokens against one issuer's JWKS.
type Verifier struct {
	cfg   Config
	log   *slog.Logger
	now   func() time.Time
	keys  *keyCache
	allow map[string]bool
}

// New checks the configuration and builds a Verifier. It does no network I/O.
func New(cfg Config) (*Verifier, error) {
	if err := ValidateIssuer(cfg.Issuer); err != nil {
		return nil, fmt.Errorf("issuer: %w", err)
	}
	if cfg.Audience == "" {
		return nil, errors.New("an audience is required with an issuer")
	}
	if cfg.IdentityClaim == "" {
		cfg.IdentityClaim = "email"
	}
	if err := ValidateIdentityClaim(cfg.IdentityClaim); err != nil {
		return nil, fmt.Errorf("identity claim: %w", err)
	}
	v := &Verifier{cfg: cfg, log: cfg.Log, now: cfg.Now}
	if v.log == nil {
		v.log = slog.New(slog.DiscardHandler)
	}
	if v.now == nil {
		v.now = time.Now
	}
	v.keys = newKeyCache(&cfg, v.now, v.log)
	return v, nil
}

// Result is a successful verification.
type Result struct {
	AuthnID string
	JTIHash string // short hash of jti, for logs; "" when the token has no jti
}

type claims map[string]json.RawMessage

// Verify checks token and returns the identity. The error is a *Reject.
func (v *Verifier) Verify(ctx context.Context, token string) (Result, error) {
	var zero Result
	if len(token) > MaxTokenBytes {
		return zero, reject(ReasonTooLarge)
	}
	if token == "" {
		return zero, reject(ReasonMalformed)
	}
	for i := 0; i < len(token); i++ { // base64url and dots only
		c := token[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return zero, reject(ReasonMalformed)
		}
	}
	switch strings.Count(token, ".") {
	case 2:
	case 4:
		return zero, reject(ReasonJWE) // compact JWE
	default:
		return zero, reject(ReasonMalformed)
	}
	hdrB64, _, _ := strings.Cut(token, ".")
	hdrJSON, err := base64.RawURLEncoding.DecodeString(hdrB64)
	if err != nil {
		return zero, reject(ReasonMalformed)
	}
	var hdr struct {
		Alg  string          `json:"alg"`
		Kid  string          `json:"kid"`
		Enc  string          `json:"enc"`
		Crit json.RawMessage `json:"crit"`
	}
	if err := json.Unmarshal(hdrJSON, &hdr); err != nil {
		return zero, reject(ReasonMalformed)
	}
	if hdr.Enc != "" {
		return zero, reject(ReasonJWE)
	}
	if len(hdr.Crit) != 0 { // we implement no critical extensions
		return zero, reject(ReasonMalformed)
	}
	var alg jose.SignatureAlgorithm
	switch hdr.Alg {
	case "RS256":
		alg = jose.RS256
	case "ES256":
		alg = jose.ES256
	default: // none, HS*, RS384, PS*, EdDSA, ... and anything else
		return zero, reject(ReasonUnsupportedAlg)
	}
	if hdr.Kid == "" || len(hdr.Kid) > 256 {
		return zero, reject(ReasonMissingKID)
	}
	jws, err := jose.ParseSigned(token, []jose.SignatureAlgorithm{jose.RS256, jose.ES256})
	if err != nil || len(jws.Signatures) != 1 {
		return zero, reject(ReasonMalformed)
	}
	cands, err := v.keys.lookup(ctx, hdr.Kid)
	if err != nil {
		return zero, err
	}
	var payload []byte
	sawType := false
	for i := range cands {
		pub, ok := keyFor(&cands[i], alg)
		if !ok {
			continue
		}
		sawType = true
		if p, err := jws.Verify(pub); err == nil {
			payload = p
			break
		}
	}
	if payload == nil {
		if !sawType {
			return zero, reject(ReasonKeyMismatch)
		}
		return zero, reject(ReasonBadSignature)
	}
	// The signature verified: from here the claims are trustworthy.
	return v.checkClaims(payload)
}

// keyFor returns the public key if it may verify alg: use sig (or unset), a
// matching `alg` if the JWK states one, and the right key type, curve and size.
func keyFor(k *jose.JSONWebKey, alg jose.SignatureAlgorithm) (any, bool) {
	if k.Use != "" && k.Use != "sig" {
		return nil, false
	}
	if k.Algorithm != "" && k.Algorithm != string(alg) {
		return nil, false
	}
	switch pub := k.Key.(type) {
	case *rsa.PublicKey:
		if alg == jose.RS256 && pub.N.BitLen() >= minRSABits {
			return pub, true
		}
	case *ecdsa.PublicKey:
		if alg == jose.ES256 && pub.Curve == elliptic.P256() {
			return pub, true
		}
	}
	return nil, false
}

func (v *Verifier) checkClaims(payload []byte) (Result, error) {
	var zero Result
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	var c claims
	if err := dec.Decode(&c); err != nil || c == nil {
		return zero, reject(ReasonBadClaims)
	}
	if dec.More() {
		return zero, reject(ReasonBadClaims)
	}
	var iss string
	if raw, ok := c["iss"]; !ok || json.Unmarshal(raw, &iss) != nil {
		return zero, reject(ReasonIssuer)
	}
	if iss != v.cfg.Issuer {
		return zero, reject(ReasonIssuer)
	}
	aud, ok := audiences(c["aud"])
	if !ok {
		return zero, reject(ReasonAudience)
	}
	found := false
	for _, a := range aud {
		if a == v.cfg.Audience {
			found = true
		}
	}
	if !found {
		return zero, reject(ReasonAudience)
	}
	now := v.now()
	exp, ok := numericDate(c["exp"])
	if !ok {
		return zero, reject(ReasonBadClaims) // exp is required
	}
	if now.After(exp.Add(ClockSkew)) {
		return zero, reject(ReasonExpired)
	}
	for _, name := range []string{"nbf", "iat"} {
		raw, present := c[name]
		if !present {
			continue
		}
		t, ok := numericDate(raw)
		if !ok {
			return zero, reject(ReasonBadClaims)
		}
		if t.After(now.Add(ClockSkew)) {
			return zero, reject(ReasonNotYetValid)
		}
	}
	var id string
	if raw, ok := c[v.cfg.IdentityClaim]; !ok || json.Unmarshal(raw, &id) != nil || id == "" {
		return zero, reject(ReasonNoIdentity)
	}
	if len(id) > MaxIdentityBytes || !utf8.ValidString(id) || strings.TrimSpace(id) != id {
		return zero, reject(ReasonNoIdentity)
	}
	for _, r := range id {
		if r < 0x20 || r == 0x7f {
			return zero, reject(ReasonNoIdentity)
		}
	}
	if v.cfg.IdentityClaim == "email" {
		// An explicit "not verified" must not become a login name. Issuers
		// that omit the claim are accepted (documented).
		if raw, ok := c["email_verified"]; ok {
			var b bool
			var s string
			if json.Unmarshal(raw, &b) == nil && !b || json.Unmarshal(raw, &s) == nil && strings.EqualFold(s, "false") {
				return zero, reject(ReasonUnverified)
			}
		}
	}
	res := Result{AuthnID: id}
	var jti string
	if raw, ok := c["jti"]; ok && json.Unmarshal(raw, &jti) == nil && jti != "" {
		sum := sha256.Sum256([]byte(jti))
		res.JTIHash = hex.EncodeToString(sum[:4])
	}
	return res, nil
}

// audiences accepts a string or an array of strings.
func audiences(raw json.RawMessage) ([]string, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return []string{one}, true
	}
	var many []string
	if json.Unmarshal(raw, &many) == nil {
		return many, true
	}
	return nil, false
}

// numericDate reads a JSON number of seconds (integers or fractions).
func numericDate(raw json.RawMessage) (time.Time, bool) {
	if len(raw) == 0 {
		return time.Time{}, false
	}
	var n json.Number
	if json.Unmarshal(raw, &n) != nil {
		return time.Time{}, false
	}
	f, err := n.Float64()
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > 1e11 {
		return time.Time{}, false
	}
	sec, frac := math.Modf(f)
	return time.Unix(int64(sec), int64(frac*1e9)), true
}
