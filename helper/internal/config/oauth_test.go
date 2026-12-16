package config

import (
	"strings"
	"testing"
)

func oauthFlags(extra ...string) []string {
	return base(append([]string{"--oauth-issuer", "https://auth.example", "--oauth-audience", "db-1",
		"--oauth-socket", "/var/lib/postgresql/x/pg_connect_oauth.sock"}, extra...)...)
}

func TestOAuthFlags(t *testing.T) {
	c, err := Parse(base(), true)
	if err != nil || c.OAuthIssuer != "" || c.OAuthSocket != "" {
		t.Fatalf("OAuth must be off without flags: %v %+v", err, c)
	}
	c, err = Parse(oauthFlags(), true)
	if err != nil || c.OAuthIssuer != "https://auth.example" || c.OAuthAudience != "db-1" || c.OAuthIdentityClaim != "email" || c.OAuthCAFile != "" {
		t.Fatalf("defaults: %v %+v", err, c)
	}
	c, err = Parse(oauthFlags("--oauth-identity-claim", "sub", "--oauth-ca-file", "/etc/ca.pem"), true)
	if err != nil || c.OAuthIdentityClaim != "sub" || c.OAuthCAFile != "/etc/ca.pem" {
		t.Fatalf("values: %v %+v", err, c)
	}
}

func TestOAuthFlagsReject(t *testing.T) {
	long := "/" + strings.Repeat("a", 120)
	cases := map[string][]string{
		"audience missing":         base("--oauth-issuer", "https://a.example", "--oauth-socket", "/s"),
		"socket missing":           base("--oauth-issuer", "https://a.example", "--oauth-audience", "x"),
		"audience without issuer":  base("--oauth-audience", "x"),
		"socket without issuer":    base("--oauth-socket", "/s"),
		"claim without issuer":     base("--oauth-identity-claim", "sub"),
		"ca without issuer":        base("--oauth-ca-file", "/ca"),
		"http issuer (production)": oauthFlags2("http://auth.example"),
		"issuer with query":        oauthFlags2("https://auth.example/?x=1"),
		"issuer with userinfo":     oauthFlags2("https://u:p@auth.example"),
		"issuer not a URL":         oauthFlags2("auth.example"),
		"claim name":               oauthFlags("--oauth-identity-claim", "name"),
		"claim empty":              oauthFlags("--oauth-identity-claim", ""),
		"relative socket":          base("--oauth-issuer", "https://a.example", "--oauth-audience", "x", "--oauth-socket", "s.sock"),
		"socket path too long":     base("--oauth-issuer", "https://a.example", "--oauth-audience", "x", "--oauth-socket", long),
		"relative ca":              oauthFlags("--oauth-ca-file", "ca.pem"),
		"audience with whitespace": base("--oauth-issuer", "https://a.example", "--oauth-audience", "a b", "--oauth-socket", "/s"),
		"duplicate issuer":         oauthFlags("--oauth-issuer", "https://b.example"),
		"unknown oauth flag":       oauthFlags("--oauth-jwks", "https://x"),
	}
	for name, args := range cases {
		if name == "http issuer (production)" && testHooksBuild {
			continue // the testhooks build allows http by design
		}
		if _, err := Parse(args, true); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func oauthFlags2(issuer string) []string {
	return base("--oauth-issuer", issuer, "--oauth-audience", "x", "--oauth-socket", "/s")
}

func TestParseOAuthOnly(t *testing.T) {
	c, err := ParseOAuthOnly([]string{"--oauth-issuer", "https://a.example", "--oauth-audience", "x", "--oauth-socket", "/s", "--log-level", "debug"})
	if err != nil || c.LogLevel != "debug" || c.OAuthIdentityClaim != "email" {
		t.Fatalf("%v %+v", err, c)
	}
	for name, args := range map[string][]string{
		"no issuer":   {"--oauth-audience", "x", "--oauth-socket", "/s"},
		"tunnel flag": {"--oauth-issuer", "https://a.example", "--oauth-audience", "x", "--oauth-socket", "/s", "--vpc", "a/b"},
		"status fd":   {"--oauth-issuer", "https://a.example", "--oauth-audience", "x", "--oauth-socket", "/s", "--status-fd", "3"},
		"no audience": {"--oauth-issuer", "https://a.example", "--oauth-socket", "/s"},
	} {
		if _, err := ParseOAuthOnly(args); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
