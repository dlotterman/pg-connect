// Package config parses the helper's settings, from the command line (`run`) or
// from the worker's configuration channel (docs/helper-contract.md), and guards
// the files they name.
package config

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"pg-connect/helper/internal/oauth"
)

// LaunchWord is the mandatory first argument of a supervised launch.
const LaunchWord = "pgc-supervised-v2"

// MaxPendingLimit is the largest --max-pending.
const MaxPendingLimit = 1024

type Config struct {
	Authority  string
	Endpoint   string
	ServerName string // TLS name to verify; empty means the authority's host
	VPC        string
	CAFile     string
	KeyFile    string
	GrantFile  string
	Policy     string
	Key        string // hex seed, instead of KeyFile; only from the worker
	PolicyText string // the policy itself, instead of Policy; only from the worker
	Backend    netip.AddrPort
	ListenPort uint16
	HTTP       string
	RequireTLS bool // refuse a peer whose session doesn't start with TLS (contract section 1)
	Sandbox    bool // confine the helper once it runs (internal/sandbox)

	MaxConnections int
	MaxPending     int
	MaxPerPeer     int
	SetupTimeout   time.Duration
	DrainTimeout   time.Duration
	Keepalive      time.Duration

	// OAuth verification (contract "OAuth verification"); all empty unless
	// --oauth-issuer is given.
	OAuthIssuer        string
	OAuthAudience      string
	OAuthIdentityClaim string
	OAuthCAFile        string
	OAuthSocket        string

	LogLevel string // `run` only
}

// Defaults are the contract's table.
func Defaults() Config {
	return Config{
		Backend:        netip.MustParseAddrPort("127.0.0.1:5432"),
		ListenPort:     5432,
		HTTP:           "auto",
		MaxConnections: 64,
		MaxPending:     16,
		MaxPerPeer:     8,
		SetupTimeout:   10 * time.Second,
		DrainTimeout:   10 * time.Second,
		Keepalive:      5 * time.Second,
		Sandbox:        true,
		LogLevel:       "info",
	}
}

type pair struct{ name, value string }

// Parse reads the `--name value` pairs of `run`. It refuses unknown flags,
// missing, empty or invalid values and duplicates.
func Parse(args []string) (*Config, error) {
	var pairs []pair
	for i := 0; i < len(args); i += 2 {
		name := args[i]
		if !strings.HasPrefix(name, "--") {
			return nil, fmt.Errorf("unexpected argument %q", name)
		}
		name = name[2:]
		if i+1 >= len(args) || args[i+1] == "" || strings.HasPrefix(args[i+1], "--") {
			return nil, fmt.Errorf("--%s: missing value", name)
		}
		pairs = append(pairs, pair{name, args[i+1]})
	}
	return build(pairs, false)
}

// build applies the pairs and checks the whole. supervised refuses --log-level.
func build(pairs []pair, supervised bool) (*Config, error) {
	c := Defaults()
	seen := map[string]bool{}
	for _, p := range pairs {
		if p.value == "" {
			return nil, fmt.Errorf("--%s: missing value", p.name)
		}
		if seen[p.name] {
			return nil, fmt.Errorf("--%s given twice", p.name)
		}
		seen[p.name] = true
		if err := c.set(p.name, p.value, supervised); err != nil {
			return nil, fmt.Errorf("--%s: %w", p.name, err)
		}
	}
	for _, req := range []string{"authority", "vpc"} {
		if !seen[req] {
			return nil, fmt.Errorf("--%s is required", req)
		}
	}
	if err := c.checkOAuth(seen); err != nil {
		return nil, err
	}
	if seen["policy"] == seen["policy-text"] {
		return nil, errors.New("--policy is required")
	}
	if n := btoi(seen["key-file"]) + btoi(seen["grant-file"]) + btoi(seen["key"]); n != 1 {
		return nil, errors.New("exactly one of --key-file and --grant-file is required")
	}
	return &c, nil
}

func (c *Config) set(name, v string, supervised bool) error {
	switch name {
	case "authority":
		c.Authority = v
		return hostPort(v, false)
	case "endpoint":
		c.Endpoint = v
		return hostPort(v, true)
	case "server-name":
		c.ServerName = v
		return serverName(v)
	case "vpc":
		c.VPC = v
		return CheckVPC(v)
	case "ca-file":
		c.CAFile = v
		return abs(v)
	case "key-file":
		c.KeyFile = v
		return abs(v)
	case "key", "policy-text":
		// Settings that hold content. They never go on a command line.
		if !supervised {
			return errors.New("unknown flag")
		}
		if name == "policy-text" {
			c.PolicyText = v
			return nil
		}
		c.Key = v
		_, err := parseSeed([]byte(v))
		return err
	case "grant-file":
		c.GrantFile = v
		return abs(v)
	case "policy":
		c.Policy = v
		return abs(v)
	case "backend":
		ap, err := netip.ParseAddrPort(v)
		if err != nil || !ap.Addr().Is4() || !ap.Addr().IsLoopback() || ap.Port() == 0 {
			return errors.New("want an IPv4 loopback host:port such as 127.0.0.1:5432")
		}
		c.Backend = ap
	case "listen-port":
		n, err := num(v, 1, 65535)
		c.ListenPort = uint16(n)
		return err
	case "http":
		if v != "auto" && v != "h3" && v != "h2" {
			return errors.New("want auto, h3 or h2")
		}
		c.HTTP = v
	case "require-tls":
		if v != "on" && v != "off" {
			return errors.New("want on or off")
		}
		c.RequireTLS = v == "on"
	case "sandbox":
		if v != "on" && v != "off" {
			return errors.New("want on or off")
		}
		c.Sandbox = v == "on"
	case "max-connections":
		return numInto(&c.MaxConnections, v, 1, 1024)
	case "max-pending":
		return numInto(&c.MaxPending, v, 1, MaxPendingLimit)
	case "max-connections-per-peer":
		return numInto(&c.MaxPerPeer, v, 1, 1024)
	case "setup-timeout-ms":
		return msInto(&c.SetupTimeout, v, 1, 120000)
	case "drain-timeout-ms":
		return msInto(&c.DrainTimeout, v, 0, 3600000)
	case "keepalive-ms":
		// Kernel TCP keepalive has whole-second resolution.
		return msInto(&c.Keepalive, v, 1000, 3600000)
	case "oauth-issuer":
		c.OAuthIssuer = v
		if err := oauth.ValidateIssuer(v); err != nil {
			return err
		}
	case "oauth-audience":
		if strings.IndexFunc(v, func(r rune) bool { return r <= ' ' || r == 0x7f }) >= 0 {
			return errors.New("must not contain whitespace or control characters")
		}
		c.OAuthAudience = v
	case "oauth-identity-claim":
		c.OAuthIdentityClaim = v
		return oauth.ValidateIdentityClaim(v)
	case "oauth-ca-file":
		c.OAuthCAFile = v
		return abs(v)
	case "oauth-socket":
		c.OAuthSocket = v
		if err := abs(v); err != nil {
			return err
		}
		if len(v) > oauth.MaxSocketPath || strings.ContainsRune(v, 0) {
			return fmt.Errorf("a Unix socket path is limited to %d bytes", oauth.MaxSocketPath)
		}
	case "log-level":
		if supervised {
			return errors.New("unknown flag")
		}
		if v != "debug" && v != "info" && v != "warn" && v != "error" {
			return errors.New("want debug, info, warn or error")
		}
		c.LogLevel = v
	default:
		return errors.New("unknown flag")
	}
	return nil
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

func abs(p string) error {
	if !filepath.IsAbs(p) {
		return errors.New("path must be absolute")
	}
	return nil
}

// serverName accepts a DNS name (letters, digits, '-', '.') or an IP literal,
// with no port: the TLS name the provider's certificate is verified against.
func serverName(v string) error {
	if v == "" || len(v) > 253 {
		return errors.New("want a DNS name or IP address")
	}
	if _, err := netip.ParseAddr(strings.Trim(v, "[]")); err == nil {
		return nil
	}
	for _, r := range v {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '.') {
			return errors.New("want a DNS name or IP address, no port")
		}
	}
	if strings.HasPrefix(v, ".") || strings.HasPrefix(v, "-") || strings.Contains(v, "..") {
		return errors.New("want a DNS name or IP address")
	}
	return nil
}

// CheckAuthority reports whether v is a value --authority accepts: host[:port].
func CheckAuthority(v string) error { return hostPort(v, false) }

// CheckVPC reports whether v is a value --vpc accepts: namespace/name.
func CheckVPC(v string) error {
	ns, n, ok := strings.Cut(v, "/")
	if !ok || ns == "" || n == "" || strings.ContainsAny(v, " \t\r\n") || strings.Count(v, "/") != 1 {
		return errors.New("want namespace/name")
	}
	return nil
}

// hostPort accepts host[:port] (the authority) or host:port (the endpoint).
// No scheme, path, userinfo or whitespace.
func hostPort(v string, needPort bool) error {
	if strings.ContainsAny(v, "/@ \t\r\n?#") || strings.Contains(v, "://") {
		return errors.New("want host[:port], no scheme or path")
	}
	host, port := v, ""
	if strings.HasPrefix(v, "[") {
		end := strings.Index(v, "]")
		if end < 0 {
			return errors.New("bad IPv6 literal")
		}
		host, port = v[1:end], strings.TrimPrefix(v[end+1:], ":")
	} else if i := strings.LastIndex(v, ":"); i >= 0 && strings.Count(v, ":") == 1 {
		host, port = v[:i], v[i+1:]
	}
	if host == "" {
		return errors.New("empty host")
	}
	if port != "" {
		if _, err := num(port, 1, 65535); err != nil {
			return errors.New("bad port")
		}
	} else if needPort {
		return errors.New("want host:port")
	}
	return nil
}

func num(v string, lo, hi int) (int, error) {
	for _, r := range v {
		if r < '0' || r > '9' {
			return 0, errors.New("want a decimal number")
		}
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lo || n > hi {
		return 0, fmt.Errorf("want %d..%d", lo, hi)
	}
	return n, nil
}

func numInto(dst *int, v string, lo, hi int) error {
	n, err := num(v, lo, hi)
	if err == nil {
		*dst = n
	}
	return err
}

func msInto(dst *time.Duration, v string, lo, hi int) error {
	n, err := num(v, lo, hi)
	if err == nil {
		*dst = time.Duration(n) * time.Millisecond
	}
	return err
}

// ReadPolicy returns the policy text, or reads the policy file under the file rules.
func (c *Config) ReadPolicy() ([]byte, error) {
	if c.PolicyText != "" {
		return []byte(c.PolicyText), nil
	}
	return ReadFile(c.Policy, false)
}

// RootCAs reads the CA file, or returns nil (system roots) when none is set.
func (c *Config) RootCAs() (*x509.CertPool, error) {
	if c.CAFile == "" {
		return nil, nil
	}
	pem, err := ReadFile(c.CAFile, false)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%s: no PEM certificate", c.CAFile)
	}
	return pool, nil
}

// SigningKey takes the Ed25519 seed from the configuration or the key file.
func (c *Config) SigningKey() (ed25519.PrivateKey, error) {
	if c.Key != "" {
		return parseSeed([]byte(c.Key))
	}
	b, err := ReadFile(c.KeyFile, true)
	if err != nil {
		return nil, err
	}
	key, err := parseSeed(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", c.KeyFile, err)
	}
	return key, nil
}

// parseSeed accepts 64 hex characters or 32 raw bytes. Its error never quotes them.
func parseSeed(b []byte) (ed25519.PrivateKey, error) {
	seed := b
	if len(b) != ed25519.SeedSize {
		var err error
		seed, err = hex.DecodeString(strings.TrimSpace(string(b)))
		if err != nil || len(seed) != ed25519.SeedSize {
			return nil, errors.New("want 32 raw bytes or 64 hex characters")
		}
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// checkOAuth enforces the OAuth flag rules: --oauth-issuer needs --oauth-audience and
// --oauth-socket, and the other --oauth-* flags make no sense without an issuer.
func (c *Config) checkOAuth(seen map[string]bool) error {
	if c.OAuthIssuer == "" {
		for _, f := range []string{"oauth-audience", "oauth-identity-claim", "oauth-ca-file", "oauth-socket"} {
			if seen[f] {
				return fmt.Errorf("--%s requires --oauth-issuer", f)
			}
		}
		return nil
	}
	if !seen["oauth-audience"] {
		return errors.New("--oauth-issuer requires --oauth-audience")
	}
	if !seen["oauth-socket"] {
		return errors.New("--oauth-issuer requires --oauth-socket")
	}
	if c.OAuthIdentityClaim == "" {
		c.OAuthIdentityClaim = "email"
	}
	return nil
}

// ParseOAuthOnly parses the flags of the standalone `oauth-serve` mode (the
// verifier without the tunnel): the --oauth-* flags, all required but
// --oauth-identity-claim and --oauth-ca-file, plus --log-level.
func ParseOAuthOnly(args []string) (*Config, error) {
	c := Defaults()
	seen := map[string]bool{}
	for i := 0; i < len(args); i += 2 {
		name := args[i]
		if !strings.HasPrefix(name, "--") {
			return nil, fmt.Errorf("unexpected argument %q", name)
		}
		name = name[2:]
		if !strings.HasPrefix(name, "oauth-") && name != "log-level" {
			return nil, fmt.Errorf("--%s: unknown flag", name)
		}
		if i+1 >= len(args) || args[i+1] == "" || strings.HasPrefix(args[i+1], "--") {
			return nil, fmt.Errorf("--%s: missing value", name)
		}
		if seen[name] {
			return nil, fmt.Errorf("--%s given twice", name)
		}
		seen[name] = true
		if err := c.set(name, args[i+1], false); err != nil {
			return nil, fmt.Errorf("--%s: %w", name, err)
		}
	}
	if !seen["oauth-issuer"] {
		return nil, errors.New("--oauth-issuer is required")
	}
	if err := c.checkOAuth(seen); err != nil {
		return nil, err
	}
	return &c, nil
}

// OAuthRootCAs reads --oauth-ca-file, or returns nil (system roots).
func (c *Config) OAuthRootCAs() (*x509.CertPool, error) {
	if c.OAuthCAFile == "" {
		return nil, nil
	}
	pem, err := ReadFile(c.OAuthCAFile, false)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%s: no PEM certificate", c.OAuthCAFile)
	}
	return pool, nil
}
