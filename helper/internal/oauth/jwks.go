package oauth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	jose "github.com/go-jose/go-jose/v4"
)

const (
	maxDiscoveryBytes = 256 << 10
	maxJWKSBytes      = 1 << 20
	maxKeys           = 64
)

// keyCache holds the issuer's JWKS: fetched through discovery, refreshed on an
// unknown kid (rate limited) and in the background before the TTL ends.
type keyCache struct {
	cfg *Config
	now func() time.Time
	log *slog.Logger
	hc  *http.Client

	sem chan struct{} // one fetch at a time; waiters honour their context

	mu          sync.Mutex
	keys        []jose.JSONWebKey
	loaded      bool
	fetchedAt   time.Time
	ttl         time.Duration
	lastAttempt time.Time
	lastErr     error
}

func newKeyCache(cfg *Config, now func() time.Time, log *slog.Logger) *keyCache {
	kc := &keyCache{cfg: cfg, now: now, log: log, hc: cfg.HTTPClient, sem: make(chan struct{}, 1)}
	if kc.hc == nil {
		kc.hc = newHTTPClient(cfg.RootCAs)
	}
	return kc
}

// newHTTPClient is the host-network client. The standard proxy environment
// variables apply (http.ProxyFromEnvironment; nothing is configured here),
// TLS is always verified against roots (nil: system roots), and redirects are
// refused.
func newHTTPClient(roots *x509.CertPool) *http.Client {
	return &http.Client{
		Timeout: FetchTimeout,
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
			TLSHandshakeTimeout:   5 * time.Second,
			ResponseHeaderTimeout: 8 * time.Second,
			MaxIdleConns:          2,
			IdleConnTimeout:       60 * time.Second,
			ForceAttemptHTTP2:     true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (kc *keyCache) cached(kid string) ([]jose.JSONWebKey, bool) {
	kc.mu.Lock()
	defer kc.mu.Unlock()
	if !kc.loaded || kc.now().Sub(kc.fetchedAt) >= kc.ttl {
		return nil, false
	}
	return kc.byKID(kid)
}

func (kc *keyCache) byKID(kid string) ([]jose.JSONWebKey, bool) {
	var out []jose.JSONWebKey
	for _, k := range kc.keys {
		if k.KeyID == kid {
			out = append(out, k)
		}
	}
	return out, len(out) > 0
}

// lookup returns the keys for kid. An unknown kid, or an expired cache, causes
// one refresh, at most once per MinKeyRefresh. Stale keys (up to MaxStale old)
// still serve a known kid when the issuer cannot be reached.
func (kc *keyCache) lookup(ctx context.Context, kid string) ([]jose.JSONWebKey, error) {
	if ks, ok := kc.cached(kid); ok {
		return ks, nil
	}
	select {
	case kc.sem <- struct{}{}:
		defer func() { <-kc.sem }()
	case <-ctx.Done():
		return nil, reject(ReasonKeysUnavailable)
	}
	if ks, ok := kc.cached(kid); ok { // another request refreshed meanwhile
		return ks, nil
	}
	kc.mu.Lock()
	may := kc.lastAttempt.IsZero() || kc.now().Sub(kc.lastAttempt) >= MinKeyRefresh
	kc.mu.Unlock()
	var ferr error
	if may {
		ferr = kc.refresh(ctx)
		if ks, ok := kc.cached(kid); ok {
			return ks, nil
		}
	}
	kc.mu.Lock()
	defer kc.mu.Unlock()
	usable := kc.loaded && kc.now().Sub(kc.fetchedAt) < MaxStale
	if usable {
		if ks, ok := kc.byKID(kid); ok {
			return ks, nil // stale but known
		}
	}
	if !usable || ferr != nil {
		return nil, reject(ReasonKeysUnavailable)
	}
	return nil, reject(ReasonUnknownKID)
}

// refresh fetches discovery and the JWKS. The caller holds kc.sem.
func (kc *keyCache) refresh(ctx context.Context) error {
	kc.mu.Lock()
	kc.lastAttempt = kc.now()
	kc.mu.Unlock()
	keys, ttl, err := kc.fetch(ctx)
	kc.mu.Lock()
	defer kc.mu.Unlock()
	if err != nil {
		kc.lastErr = err
		kc.log.Warn("oauth: could not refresh the issuer keys", "err", err)
		return err
	}
	kc.lastErr = nil
	kc.keys, kc.loaded, kc.fetchedAt, kc.ttl = keys, true, kc.now(), ttl
	kc.log.Info("oauth: issuer keys loaded", "keys", len(keys), "ttl", ttl)
	return nil
}

// Refresh forces a fetch (start-up warm-up and the background loop).
func (kc *keyCache) Refresh(ctx context.Context) error {
	select {
	case kc.sem <- struct{}{}:
		defer func() { <-kc.sem }()
	case <-ctx.Done():
		return ctx.Err()
	}
	return kc.refresh(ctx)
}

// nextRefresh is how long to wait before the background refresh: 3/4 of the
// TTL after a good fetch, one minute after a failure.
func (kc *keyCache) nextRefresh() time.Duration {
	kc.mu.Lock()
	defer kc.mu.Unlock()
	if !kc.loaded || kc.lastErr != nil {
		return time.Minute
	}
	d := kc.fetchedAt.Add(kc.ttl * 3 / 4).Sub(kc.now())
	return max(d, time.Second)
}

func (kc *keyCache) fetch(ctx context.Context) ([]jose.JSONWebKey, time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, FetchTimeout)
	defer cancel()
	issuer := strings.TrimSuffix(kc.cfg.Issuer, "/")
	body, _, err := kc.get(ctx, issuer+"/.well-known/openid-configuration", maxDiscoveryBytes)
	if err != nil {
		return nil, 0, fmt.Errorf("discovery: %w", err)
	}
	var doc struct {
		Issuer  string `json:"issuer"`
		JWKSURI string `json:"jwks_uri"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, 0, errors.New("discovery: not JSON")
	}
	if doc.Issuer != kc.cfg.Issuer {
		return nil, 0, errors.New("discovery: issuer does not match the configured issuer")
	}
	u, err := url.Parse(doc.JWKSURI)
	if err != nil || !(u.Scheme == "https" || (allowHTTP && u.Scheme == "http")) || u.Host == "" || u.User != nil {
		return nil, 0, errors.New("discovery: jwks_uri must be an https URL")
	}
	body, hdr, err := kc.get(ctx, doc.JWKSURI, maxJWKSBytes)
	if err != nil {
		return nil, 0, fmt.Errorf("jwks: %w", err)
	}
	var set struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := json.Unmarshal(body, &set); err != nil || len(set.Keys) > maxKeys {
		return nil, 0, errors.New("jwks: not a key set")
	}
	var keys []jose.JSONWebKey
	for _, raw := range set.Keys {
		var k jose.JSONWebKey
		if err := k.UnmarshalJSON(raw); err != nil || !k.Valid() || !k.IsPublic() || k.KeyID == "" {
			continue // unsupported type, private, or no kid: unusable
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return nil, 0, errors.New("jwks: no usable public keys")
	}
	return keys, ttlFrom(hdr.Get("Cache-Control")), nil
}

func (kc *keyCache) get(ctx context.Context, u string, limit int64) ([]byte, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "pg-connect-helper")
	resp, err := kc.hc.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("request failed: %w", scrub(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, nil, fmt.Errorf("read: %w", scrub(err))
	}
	if int64(len(b)) > limit {
		return nil, nil, errors.New("response too large")
	}
	return b, resp.Header, nil
}

// scrub drops the URL from a *url.Error to keep log lines short.
func scrub(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// ttlFrom reads Cache-Control max-age and clamps it to MinTTL..MaxTTL; with no
// usable max-age it returns DefaultTTL.
func ttlFrom(cc string) time.Duration {
	for _, d := range strings.Split(cc, ",") {
		d = strings.TrimSpace(d)
		if len(d) > 8 && strings.EqualFold(d[:8], "max-age=") {
			n, err := strconv.ParseInt(strings.Trim(d[8:], `"`), 10, 64)
			if err != nil || n < 0 {
				return DefaultTTL
			}
			if n > int64(MaxTTL/time.Second) {
				return MaxTTL
			}
			return min(max(time.Duration(n)*time.Second, MinTTL), MaxTTL)
		}
	}
	return DefaultTTL
}

// Start warms the cache and refreshes it in the background until stop closes.
// It never blocks the caller. Failures are logged and retried every minute;
// requests for an unknown kid trigger their own (rate-limited) refresh.
func (v *Verifier) Start(stop <-chan struct{}) {
	sleep := v.cfg.Sleep
	if sleep == nil {
		sleep = realSleep
	}
	go func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() { <-stop; cancel() }()
		for {
			_ = v.keys.Refresh(ctx)
			if !sleep(v.keys.nextRefresh(), stop) {
				return
			}
		}
	}()
}

func realSleep(d time.Duration, stop <-chan struct{}) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-stop:
		return false
	}
}
