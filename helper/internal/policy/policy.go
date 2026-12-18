// Package policy maps a peer's IPv6 source prefix to the loopback source
// address the helper dials the backend from, so pg_hba.conf can tell peers
// apart. Longest prefix wins. No match means: refuse at SYN time.
//
// File format, one rule per line, '#' comments:
//
//	fd20:0:ff:a::/64   127.0.1.17
//
// The prefix must be a canonical IPv6 prefix (host bits zero, no IPv4-mapped
// form). The source must be in 127.0.0.0/8 and not 127.0.0.1: 127.0.0.1 is
// what broad `host ... 127.0.0.1/32` pg_hba rules and local tooling use.
// Two rules with the same prefix are an error. Two prefixes may share a source.
package policy

import (
	"bufio"
	"fmt"
	"net/netip"
	"sort"
	"strings"
	"sync/atomic"
)

type Rule struct {
	Prefix netip.Prefix
	Source netip.Addr
}

// Table is an immutable, parsed policy.
type Table struct {
	rules []Rule // longest prefix first
	Gen   uint64 // load generation, starts at 1
	// RequireTLS says whether an admitted peer must start TLS. It is part of the
	// table so that a reload publishes who may connect and how in one step.
	RequireTLS bool
}

var loopbackNet = netip.MustParsePrefix("127.0.0.0/8")

// ParseSource validates a backend source address.
func ParseSource(s string) (netip.Addr, error) {
	a, err := netip.ParseAddr(s)
	if err != nil || !a.Is4() || !loopbackNet.Contains(a) {
		return netip.Addr{}, fmt.Errorf("%q is not an IPv4 address in 127.0.0.0/8", s)
	}
	if a == netip.AddrFrom4([4]byte{127, 0, 0, 1}) {
		return netip.Addr{}, fmt.Errorf("%q is refused: pg_hba rules for 127.0.0.1 are too broad; use another 127.x.y.z", s)
	}
	return a, nil
}

// Parse parses policy text. Every problem is an error naming the line; a
// table is returned only when the whole text is valid.
func Parse(text string) (*Table, error) {
	var rules []Rule
	seen := map[netip.Prefix]int{}
	sc := bufio.NewScanner(strings.NewReader(text))
	for n := 1; sc.Scan(); n++ {
		line, _, _ := strings.Cut(sc.Text(), "#")
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if len(f) != 2 {
			return nil, fmt.Errorf("line %d: want '<ipv6-prefix> <127.x.y.z>'", n)
		}
		p, err := netip.ParsePrefix(f[0])
		if err != nil || !p.Addr().Is6() || p.Addr().Is4In6() || p.Addr().Zone() != "" ||
			p != p.Masked() || p.String() != f[0] {
			return nil, fmt.Errorf("line %d: %q is not a canonical IPv6 prefix", n, f[0])
		}
		a, err := ParseSource(f[1])
		if err != nil {
			return nil, fmt.Errorf("line %d: %v", n, err)
		}
		if first, dup := seen[p]; dup {
			return nil, fmt.Errorf("line %d: duplicate prefix %s (first on line %d)", n, p, first)
		}
		seen[p] = n
		rules = append(rules, Rule{p, a})
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(rules, func(i, j int) bool { return rules[i].Prefix.Bits() > rules[j].Prefix.Bits() })
	return &Table{rules: rules}, nil
}

func (t *Table) Len() int { return len(t.rules) }

// Lookup returns the longest matching rule for peer.
func (t *Table) Lookup(peer netip.Addr) (Rule, bool) {
	peer = peer.Unmap()
	for _, r := range t.rules {
		if r.Prefix.Contains(peer) {
			return r, true
		}
	}
	return Rule{}, false
}

// Live is a Table that can be replaced atomically while in use. A bad file
// leaves the old table in place.
type Live struct {
	cur atomic.Pointer[Table]
	gen atomic.Uint64
}

// Load reads and parses the policy through read, which the caller makes
// enforce the file rules. It fails if the first load fails.
func Load(read func() ([]byte, error), requireTLS bool) (*Live, error) {
	l := &Live{}
	return l, l.Reload(read, requireTLS)
}

// Reload reads the policy again and stores it with requireTLS as one table. On
// any error the previous table stays.
func (l *Live) Reload(read func() ([]byte, error), requireTLS bool) error {
	b, err := read()
	if err != nil {
		return err
	}
	t, err := Parse(string(b))
	if err != nil {
		return err
	}
	t.RequireTLS = requireTLS
	t.Gen = l.gen.Add(1)
	l.cur.Store(t)
	return nil
}

func (l *Live) Table() *Table { return l.cur.Load() }

func (l *Live) Lookup(peer netip.Addr) (Rule, bool) { return l.cur.Load().Lookup(peer) }
