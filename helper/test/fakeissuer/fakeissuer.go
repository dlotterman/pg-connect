//go:build testhooks

// Package fakeissuer is a test-only OIDC issuer: discovery and a JWKS over TLS
// with a throwaway CA, key rotation, and a token minter that can produce
// well-formed and deliberately broken tokens (wrong alg, kid, claims, tampered
// signatures). It never talks to a real issuer and holds no real key.
package fakeissuer

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	jose "github.com/go-jose/go-jose/v4"
)

// Key is one signing key of the issuer.
type Key struct {
	KID  string
	Alg  string // RS256 or ES256
	Priv crypto.Signer
}

// Issuer is a running fake issuer.
type Issuer struct {
	URL   string // the issuer identifier (https://host:port)
	CAPEM []byte

	// Knobs (safe to change while serving).
	mu           sync.Mutex
	keys         map[string]*Key
	dir          string
	cacheControl string
	status       int           // non-zero: every request answers this status
	discIssuer   string        // non-empty: discovery reports this issuer
	jwksURI      string        // non-empty: discovery reports this jwks_uri
	delay        time.Duration // response delay

	Discovery atomic.Int64 // requests served
	JWKS      atomic.Int64

	ln  net.Listener
	srv *http.Server
}

// Options for Start.
type Options struct {
	Addr   string   // listen address; default 127.0.0.1:0
	Hosts  []string // extra SANs (DNS names or IPs); 127.0.0.1 and localhost are always present
	Dir    string   // if set, keys persist in (and are re-read from) this directory
	CAOut  string   // if set, the CA PEM is written here
	Issuer string   // issuer URL override (default https://<listen address>)
}

// Start serves on a fresh CA and server certificate.
func Start(o Options) (*Issuer, error) {
	if o.Addr == "" {
		o.Addr = "127.0.0.1:0"
	}
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	caTmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "fake issuer test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(48 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	caCert, _ := x509.ParseCertificate(caDER)
	srvKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "fake issuer"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(48 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}}
	for _, h := range o.Hosts {
		if ip := net.ParseIP(h); ip != nil {
			leaf.IPAddresses = append(leaf.IPAddresses, ip)
		} else {
			leaf.DNSNames = append(leaf.DNSNames, h)
		}
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", o.Addr)
	if err != nil {
		return nil, err
	}
	is := &Issuer{keys: map[string]*Key{}, dir: o.Dir, cacheControl: "max-age=3600", ln: ln,
		CAPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})}
	is.URL = o.Issuer
	if is.URL == "" {
		is.URL = "https://" + ln.Addr().String()
	}
	if o.CAOut != "" {
		if err := os.WriteFile(o.CAOut, is.CAPEM, 0o644); err != nil {
			return nil, err
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", is.serveDiscovery)
	mux.HandleFunc("/oauth/v2/keys", is.serveJWKS)
	is.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	tlsLn := tls.NewListener(ln, &tls.Config{MinVersion: tls.VersionTLS12,
		Certificates: []tls.Certificate{{Certificate: [][]byte{leafDER}, PrivateKey: srvKey}}})
	go is.srv.Serve(tlsLn)
	return is, nil
}

// Open is an Issuer without a server: it only mints, from the keys in dir.
func Open(dir, url string) *Issuer {
	return &Issuer{URL: url, dir: dir, keys: map[string]*Key{}}
}

// Addr is the real listen address.
func (is *Issuer) Addr() string { return is.ln.Addr().String() }

// Close stops the server.
func (is *Issuer) Close() {
	if is.srv != nil {
		_ = is.srv.Close()
	}
}

// CAPool returns the CA as a pool for clients.
func (is *Issuer) CAPool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AppendCertsFromPEM(is.CAPEM)
	return p
}

// Set knobs.
func (is *Issuer) SetCacheControl(v string)    { is.mu.Lock(); is.cacheControl = v; is.mu.Unlock() }
func (is *Issuer) SetStatus(code int)          { is.mu.Lock(); is.status = code; is.mu.Unlock() }
func (is *Issuer) SetDiscoveryIssuer(v string) { is.mu.Lock(); is.discIssuer = v; is.mu.Unlock() }
func (is *Issuer) SetJWKSURI(v string)         { is.mu.Lock(); is.jwksURI = v; is.mu.Unlock() }
func (is *Issuer) SetDelay(d time.Duration)    { is.mu.Lock(); is.delay = d; is.mu.Unlock() }

// AddKey creates and publishes a key (alg RS256 or ES256).
func (is *Issuer) AddKey(kid, alg string) (*Key, error) {
	k := &Key{KID: kid, Alg: alg}
	switch alg {
	case "RS256":
		p, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			return nil, err
		}
		k.Priv = p
	case "ES256":
		p, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		k.Priv = p
	default:
		return nil, fmt.Errorf("unsupported alg %q", alg)
	}
	is.mu.Lock()
	defer is.mu.Unlock()
	if is.dir != "" {
		if err := is.saveLocked(k); err != nil {
			return nil, err
		}
	}
	is.keys[kid] = k
	return k, nil
}

// RemoveKey unpublishes a key.
func (is *Issuer) RemoveKey(kid string) {
	is.mu.Lock()
	defer is.mu.Unlock()
	delete(is.keys, kid)
	if is.dir != "" {
		_ = os.Remove(filepath.Join(is.dir, kid+".json"))
	}
}

// PublicKeyPEM returns the PKIX PEM of a key's public half (for confusion tests).
func (k *Key) PublicKeyPEM() []byte {
	der, _ := x509.MarshalPKIXPublicKey(k.Priv.Public())
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
}

type stored struct {
	KID string          `json:"kid"`
	Alg string          `json:"alg"`
	JWK json.RawMessage `json:"jwk"`
}

func (is *Issuer) saveLocked(k *Key) error {
	jwk, err := (&jose.JSONWebKey{Key: k.Priv, KeyID: k.KID, Algorithm: k.Alg, Use: "sig"}).MarshalJSON()
	if err != nil {
		return err
	}
	b, _ := json.Marshal(stored{KID: k.KID, Alg: k.Alg, JWK: jwk})
	return os.WriteFile(filepath.Join(is.dir, k.KID+".json"), b, 0o600)
}

// reloadLocked re-reads the key directory (so a separate `mint` process and the
// `serve` process share keys).
func (is *Issuer) reloadLocked() {
	if is.dir == "" {
		return
	}
	files, _ := filepath.Glob(filepath.Join(is.dir, "*.json"))
	keys := map[string]*Key{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var s stored
		var jwk jose.JSONWebKey
		if json.Unmarshal(b, &s) != nil || jwk.UnmarshalJSON(s.JWK) != nil {
			continue
		}
		if sg, ok := jwk.Key.(crypto.Signer); ok {
			keys[s.KID] = &Key{KID: s.KID, Alg: s.Alg, Priv: sg}
		}
	}
	is.keys = keys
}

// Key returns a published key.
func (is *Issuer) Key(kid string) (*Key, error) {
	is.mu.Lock()
	defer is.mu.Unlock()
	is.reloadLocked()
	k := is.keys[kid]
	if k == nil {
		return nil, errors.New("no such key " + kid)
	}
	return k, nil
}

func (is *Issuer) gate(w http.ResponseWriter) (cc string, ok bool) {
	is.mu.Lock()
	st, d, cc := is.status, is.delay, is.cacheControl
	is.mu.Unlock()
	if d > 0 {
		time.Sleep(d)
	}
	if st != 0 {
		http.Error(w, "forced failure", st)
		return "", false
	}
	return cc, true
}

func (is *Issuer) serveDiscovery(w http.ResponseWriter, r *http.Request) {
	is.Discovery.Add(1)
	if _, ok := is.gate(w); !ok {
		return
	}
	is.mu.Lock()
	iss, uri := is.URL, is.URL+"/oauth/v2/keys"
	if is.discIssuer != "" {
		iss = is.discIssuer
	}
	if is.jwksURI != "" {
		uri = is.jwksURI
	}
	is.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"issuer": iss, "jwks_uri": uri,
		"id_token_signing_alg_values_supported": []string{"RS256", "ES256"}})
}

func (is *Issuer) serveJWKS(w http.ResponseWriter, r *http.Request) {
	is.JWKS.Add(1)
	cc, ok := is.gate(w)
	if !ok {
		return
	}
	is.mu.Lock()
	is.reloadLocked()
	kids := make([]string, 0, len(is.keys))
	for kid := range is.keys {
		kids = append(kids, kid)
	}
	sort.Strings(kids)
	var set struct {
		Keys []jose.JSONWebKey `json:"keys"`
	}
	for _, kid := range kids {
		k := is.keys[kid]
		set.Keys = append(set.Keys, jose.JSONWebKey{Key: k.Priv.Public(), KeyID: k.KID, Algorithm: k.Alg, Use: "sig"})
	}
	is.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if cc != "" {
		w.Header().Set("Cache-Control", cc)
	}
	json.NewEncoder(w).Encode(set)
}

// Mint describes a token to build.
type Mint struct {
	Kid    string         // header kid (default: the key's); "-" omits it
	Alg    string         // header alg and signing algorithm (default: the key's); "none" or "HS256" are supported
	Key    *Key           // signing key (RS256/ES256)
	HMAC   []byte         // HS256 key
	Claims map[string]any // payload
	Header map[string]any // extra or overriding header fields
	Tamper bool           // flip one signature bit after signing
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// Token builds the compact JWS.
func (m Mint) Token() (string, error) {
	hdr := map[string]any{"alg": m.Alg, "typ": "JWT"}
	if m.Key != nil {
		if m.Alg == "" {
			hdr["alg"] = m.Key.Alg
		}
		if m.Kid == "" {
			hdr["kid"] = m.Key.KID
		}
	}
	if m.Kid != "" && m.Kid != "-" {
		hdr["kid"] = m.Kid
	}
	for k, v := range m.Header {
		hdr[k] = v
	}
	hj, _ := json.Marshal(hdr)
	pj, err := json.Marshal(m.Claims)
	if err != nil {
		return "", err
	}
	in := b64(hj) + "." + b64(pj)
	var sig []byte
	switch alg, _ := hdr["alg"].(string); alg {
	case "RS256":
		rk, ok := m.Key.Priv.(*rsa.PrivateKey)
		if !ok {
			return "", errors.New("RS256 needs an RSA key")
		}
		h := sha256.Sum256([]byte(in))
		sig, err = rsa.SignPKCS1v15(rand.Reader, rk, crypto.SHA256, h[:])
	case "ES256":
		ek, ok := m.Key.Priv.(*ecdsa.PrivateKey)
		if !ok {
			return "", errors.New("ES256 needs an EC key")
		}
		h := sha256.Sum256([]byte(in))
		var r, s *big.Int
		r, s, err = ecdsa.Sign(rand.Reader, ek, h[:])
		if err == nil {
			sig = make([]byte, 64)
			r.FillBytes(sig[:32])
			s.FillBytes(sig[32:])
		}
	case "HS256":
		mac := hmac.New(sha256.New, m.HMAC)
		mac.Write([]byte(in))
		sig = mac.Sum(nil)
	case "none":
		sig = nil
	default:
		return "", fmt.Errorf("cannot sign with %q", alg)
	}
	if err != nil {
		return "", err
	}
	if m.Tamper && len(sig) > 0 {
		sig[len(sig)/2] ^= 0x01
	}
	return in + "." + b64(sig), nil
}

// DefaultClaims is a valid claim set for issuer iss and audience aud around now.
func DefaultClaims(iss, aud string, now time.Time) map[string]any {
	return map[string]any{
		"iss": iss, "sub": "user-123", "email": "alice@example.test", "aud": []string{aud, "other"},
		"client_id": "cli", "jti": fmt.Sprintf("jti-%d", now.UnixNano()),
		"iat": now.Add(-time.Minute).Unix(), "nbf": now.Add(-time.Minute).Unix(), "exp": now.Add(time.Hour).Unix(),
	}
}

// MintDefault signs DefaultClaims (plus overrides; a nil value deletes a claim)
// with key.
func (is *Issuer) MintDefault(key *Key, aud string, now time.Time, override map[string]any) string {
	c := DefaultClaims(is.URL, aud, now)
	for k, v := range override {
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
	}
	t, err := Mint{Key: key, Claims: c}.Token()
	if err != nil {
		panic(err)
	}
	return t
}

// ParseOverride parses `k=v,k2=v2` style or JSON object overrides for the CLI.
func ParseOverride(s string) (map[string]any, error) {
	if s == "" {
		return nil, nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return nil, fmt.Errorf("overrides must be a JSON object: %w", err)
	}
	return m, nil
}
