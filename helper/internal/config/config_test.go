package config

import (
	"strings"
	"testing"
	"time"
)

func base(extra ...string) []string {
	return append([]string{"--authority", "gw.example:443", "--vpc", "ns/vpc", "--policy", "/etc/p.txt",
		"--key-file", "/etc/k", "--status-fd", "3"}, extra...)
}

func TestParseDefaultsAndValues(t *testing.T) {
	c, err := Parse(base(), true)
	if err != nil {
		t.Fatal(err)
	}
	if c.Backend.String() != "127.0.0.1:5432" || c.ListenPort != 5432 || c.HTTP != "auto" ||
		c.MaxConnections != 64 || c.MaxPending != 16 || c.MaxPerPeer != 8 ||
		c.SetupTimeout != 10*time.Second || c.DrainTimeout != 10*time.Second || c.Keepalive != 5*time.Second ||
		c.StatusFD != 3 || c.Endpoint != "" || c.CAFile != "" {
		t.Fatalf("defaults: %+v", c)
	}
	c, err = Parse(base("--endpoint", "10.1.2.3:4433", "--ca-file", "/etc/ca", "--backend", "127.0.0.2:6000",
		"--listen-port", "15432", "--http", "h2", "--max-connections", "10", "--max-pending", "3",
		"--max-connections-per-peer", "2", "--setup-timeout-ms", "500", "--drain-timeout-ms", "0", "--keepalive-ms", "2000"), true)
	if err != nil {
		t.Fatal(err)
	}
	if c.Backend.String() != "127.0.0.2:6000" || c.ListenPort != 15432 || c.HTTP != "h2" || c.MaxConnections != 10 ||
		c.MaxPending != 3 || c.MaxPerPeer != 2 || c.SetupTimeout != 500*time.Millisecond || c.DrainTimeout != 0 ||
		c.Keepalive != 2*time.Second || c.Endpoint != "10.1.2.3:4433" || c.CAFile != "/etc/ca" {
		t.Fatalf("values: %+v", c)
	}
	if _, err := Parse(base()[:8], true); err == nil {
		t.Fatal("missing --status-fd accepted")
	}
}

func TestParseRejects(t *testing.T) {
	cases := map[string][]string{
		"unknown flag":      base("--frobnicate", "1"),
		"missing value":     base("--http"),
		"value is a flag":   base("--http", "--vpc"),
		"empty value":       base("--endpoint", ""),
		"duplicate":         base("--http", "h3", "--http", "h2"),
		"positional":        base("stray"),
		"relative policy":   {"--authority", "a", "--vpc", "n/v", "--policy", "p.txt", "--key-file", "/k", "--status-fd", "3"},
		"relative key":      {"--authority", "a", "--vpc", "n/v", "--policy", "/p", "--key-file", "k", "--status-fd", "3"},
		"both credentials":  base("--grant-file", "/g"),
		"bad vpc":           {"--authority", "a", "--vpc", "nospace", "--policy", "/p", "--key-file", "/k", "--status-fd", "3"},
		"vpc extra slash":   {"--authority", "a", "--vpc", "a/b/c", "--policy", "/p", "--key-file", "/k", "--status-fd", "3"},
		"authority scheme":  {"--authority", "https://a", "--vpc", "n/v", "--policy", "/p", "--key-file", "/k", "--status-fd", "3"},
		"endpoint no port":  base("--endpoint", "10.0.0.1"),
		"backend not 127":   base("--backend", "10.0.0.1:5432"),
		"backend v6":        base("--backend", "[::1]:5432"),
		"backend no port":   base("--backend", "127.0.0.1"),
		"backend port 0":    base("--backend", "127.0.0.1:0"),
		"port range":        base("--listen-port", "70000"),
		"port zero":         base("--listen-port", "0"),
		"port text":         base("--listen-port", "54x2"),
		"negative":          base("--max-connections", "-1"),
		"zero connections":  base("--max-connections", "0"),
		"too many":          base("--max-connections", "1025"),
		"setup zero":        base("--setup-timeout-ms", "0"),
		"setup huge":        base("--setup-timeout-ms", "120001"),
		"keepalive too low": base("--keepalive-ms", "999"),
		"http value":        base("--http", "h4"),
		"status-fd 4":       {"--authority", "a", "--vpc", "n/v", "--policy", "/p", "--key-file", "/k", "--status-fd", "4"},
		"log-level in v1":   base("--log-level", "debug"),
		"no credential":     {"--authority", "a", "--vpc", "n/v", "--policy", "/p", "--status-fd", "3"},
		"no authority":      {"--vpc", "n/v", "--policy", "/p", "--key-file", "/k", "--status-fd", "3"},
	}
	for name, args := range cases {
		if _, err := Parse(args, true); err == nil {
			t.Errorf("%s: accepted %v", name, args)
		}
	}
}

func TestHumanMode(t *testing.T) {
	args := []string{"--authority", "a", "--vpc", "n/v", "--policy", "/p", "--grant-file", "/g", "--log-level", "debug"}
	c, err := Parse(args, false)
	if err != nil || c.StatusFD != -1 || c.LogLevel != "debug" {
		t.Fatalf("%v %+v", err, c)
	}
	if _, err := Parse(append(args, "--status-fd", "3"), false); err == nil || !strings.Contains(err.Error(), "unknown flag") {
		t.Fatalf("status-fd in human mode: %v", err)
	}
}
