package policy

import (
	"errors"
	"net/netip"
	"strings"
	"testing"
)

func TestLongestMatch(t *testing.T) {
	tb, err := Parse(`
# broad then narrow
fd20:0:ff::/48       127.0.1.1
fd20:0:ff:a::/64     127.0.1.17   # peer A
fd20:0:ff:a:1::/80   127.0.1.99
`)
	if err != nil {
		t.Fatal(err)
	}
	if tb.Len() != 3 {
		t.Fatalf("len %d", tb.Len())
	}
	for in, want := range map[string]string{
		"fd20:0:ff:a::1":   "127.0.1.17",
		"fd20:0:ff:a:1::5": "127.0.1.99",
		"fd20:0:ff:b::1":   "127.0.1.1",
	} {
		got, ok := tb.Lookup(netip.MustParseAddr(in))
		if !ok || got.Source.String() != want {
			t.Errorf("%s -> %v %v, want %s", in, got, ok, want)
		}
	}
	if _, ok := tb.Lookup(netip.MustParseAddr("fd21::1")); ok {
		t.Error("unknown source matched")
	}
}

func TestRejectsBad(t *testing.T) {
	for name, s := range map[string]string{
		"v4 source outside 127/8": "fd20::/64 10.0.0.1",
		"non-masked prefix":       "fd20::1/64 127.0.1.1",
		"v4 prefix":               "10.0.0.0/8 127.0.1.1",
		"missing source":          "fd20::/64",
		"v6 source":               "fd20::/64 ::1",
		"127.0.0.1":               "fd20::/64 127.0.0.1",
		"duplicate prefix":        "fd20::/64 127.0.1.1\nfd20::/64 127.0.1.2",
		"duplicate same source":   "fd20::/64 127.0.1.1\nfd20::/64 127.0.1.1",
		"non-canonical text":      "FD20:0::/64 127.0.1.1",
		"v4-mapped prefix":        "::ffff:10.0.0.0/104 127.0.1.1",
		"extra field":             "fd20::/64 127.0.1.1 x",
		"zone":                    "fe80::%eth0/64 127.0.1.1",
	} {
		if _, err := Parse(s); err == nil {
			t.Errorf("%s: %q accepted", name, s)
		}
	}
	if _, err := Parse("fd20::/64 127.0.0.1"); err == nil || !strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("error should name 127.0.0.1: %v", err)
	}
	if _, err := Parse("fd20::/64 127.0.1.1\nfd21::/64 127.0.1.1"); err != nil {
		t.Errorf("two prefixes sharing a source must be allowed: %v", err)
	}
	if tb, err := Parse("# only comments\n\n"); err != nil || tb.Len() != 0 {
		t.Errorf("empty policy: %v", err)
	}
}

func TestLiveReload(t *testing.T) {
	text := "fd20::/64 127.0.1.1\n"
	var rerr error
	read := func() ([]byte, error) { return []byte(text), rerr }
	l, err := Load(read, false)
	if err != nil {
		t.Fatal(err)
	}
	if g := l.Table().Gen; g != 1 {
		t.Fatalf("first generation %d", g)
	}
	p := netip.MustParseAddr("fd20::5")
	if r, ok := l.Lookup(p); !ok || r.Source.String() != "127.0.1.1" {
		t.Fatal("lookup")
	}
	text = "fd20::/64 127.0.1.2\nfd21::/64 127.0.1.3\n"
	if err := l.Reload(read, false); err != nil {
		t.Fatal(err)
	}
	if l.Table().Gen != 2 || l.Table().Len() != 2 {
		t.Fatalf("gen %d len %d", l.Table().Gen, l.Table().Len())
	}
	// A bad file keeps the old table and does not bump the generation.
	text = "fd20::/64 127.0.0.1\n"
	if err := l.Reload(read, false); err == nil {
		t.Fatal("bad file accepted")
	}
	rerr = errors.New("read failed")
	text = "fd20::/64 127.0.1.9\n"
	if err := l.Reload(read, false); err == nil {
		t.Fatal("read error ignored")
	}
	if l.Table().Gen != 2 || l.Table().Len() != 2 {
		t.Fatal("table changed by a failed reload")
	}
	if r, _ := l.Lookup(p); r.Source.String() != "127.0.1.2" {
		t.Fatalf("old table lost: %v", r)
	}
	// A first load that fails is an error.
	if _, err := Load(func() ([]byte, error) { return []byte("bogus"), nil }, false); err == nil {
		t.Fatal("bad first load accepted")
	}
}
