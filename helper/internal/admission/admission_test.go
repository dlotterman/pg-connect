package admission

import (
	"net/netip"
	"sync"
	"testing"
)

var (
	ruleA = netip.MustParsePrefix("fd20:0:ff:a::/64")
	ruleB = netip.MustParsePrefix("fd20:0:ff:b::/64")
)

func counts(t *testing.T, l *Limiter, pending, open, rules int) {
	t.Helper()
	p, o, r := l.Counts()
	if p != pending || o != open || r != rules {
		t.Fatalf("pending/open/rules = %d/%d/%d, want %d/%d/%d", p, o, r, pending, open, rules)
	}
}

func TestPermitLifecycle(t *testing.T) {
	l := New(Limits{Pending: 2, Global: 3, PerRule: 2})
	p, why := l.Acquire(ruleA)
	if why != Granted {
		t.Fatal(why)
	}
	counts(t, l, 1, 1, 1)
	p.DialDone()
	p.DialDone() // idempotent
	counts(t, l, 0, 1, 1)
	p.Release()
	p.Release() // idempotent
	counts(t, l, 0, 0, 0)
}

// Release without DialDone (dial failure, timeout, abort) frees everything.
func TestReleaseFromEveryPath(t *testing.T) {
	l := New(Limits{Pending: 4, Global: 4, PerRule: 4})
	for name, path := range map[string]func(*Permit){
		"dial failed":       func(p *Permit) { p.Release() },
		"dial ok, closed":   func(p *Permit) { p.DialDone(); p.Release() },
		"closed twice":      func(p *Permit) { p.Release(); p.Release() },
		"release then done": func(p *Permit) { p.Release(); p.DialDone() },
		"deferred only":     func(p *Permit) { defer p.Release() },
	} {
		p, why := l.Acquire(ruleA)
		if why != Granted {
			t.Fatalf("%s: %v", name, why)
		}
		path(p)
		counts(t, l, 0, 0, 0)
	}
}

func TestOrderAndAtomicRefusal(t *testing.T) {
	l := New(Limits{Pending: 2, Global: 3, PerRule: 2})
	a1, _ := l.Acquire(ruleA)
	a2, _ := l.Acquire(ruleA)
	// pending full (2/2) wins over the per-rule limit that is also full.
	if _, why := l.Acquire(ruleA); why != RefusedPending {
		t.Fatalf("got %v", why)
	}
	a1.DialDone()
	// pending has room now; ruleA is full (2/2): per-rule refusal.
	if _, why := l.Acquire(ruleA); why != RefusedRule {
		t.Fatalf("got %v", why)
	}
	b1, why := l.Acquire(ruleB)
	if why != Granted {
		t.Fatal(why)
	}
	b1.DialDone()
	a2.DialDone()
	// global full (3/3) wins over per-rule (ruleA is also full).
	if _, why := l.Acquire(ruleA); why != RefusedGlobal {
		t.Fatalf("got %v", why)
	}
	// Refusals took nothing.
	counts(t, l, 0, 3, 2)
	if l.Refused(RefusedPending) != 1 || l.Refused(RefusedRule) != 1 || l.Refused(RefusedGlobal) != 1 {
		t.Fatalf("refusal counters %d %d %d", l.Refused(RefusedPending), l.Refused(RefusedGlobal), l.Refused(RefusedRule))
	}
	a1.Release()
	a2.Release()
	b1.Release()
	counts(t, l, 0, 0, 0)
	if l.RuleCount(ruleA) != 0 {
		t.Fatal("rule entry leaked")
	}
}

func TestConcurrentNeverExceedsAndDrainsToZero(t *testing.T) {
	l := New(Limits{Pending: 5, Global: 10, PerRule: 4})
	var wg sync.WaitGroup
	rules := []netip.Prefix{ruleA, ruleB, netip.MustParsePrefix("fd20:0:ff:c::/64")}
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				p, why := l.Acquire(rules[(g+i)%3])
				if why != Granted {
					continue
				}
				pe, op, _ := l.Counts()
				if pe > 5 || op > 10 {
					t.Errorf("limit exceeded: %d %d", pe, op)
				}
				if i%2 == 0 {
					p.DialDone()
				}
				p.Release()
			}
		}()
	}
	wg.Wait()
	counts(t, l, 0, 0, 0)
}

func TestMove(t *testing.T) {
	a, b := netip.MustParsePrefix("fd00::/64"), netip.MustParsePrefix("fd00::/96")
	l := New(Limits{Pending: 4, Global: 4, PerRule: 1})
	p, why := l.Acquire(a)
	if why != Granted {
		t.Fatal(why)
	}
	p.Move(b)
	if l.RuleCount(a) != 0 || l.RuleCount(b) != 1 {
		t.Fatalf("a %d b %d", l.RuleCount(a), l.RuleCount(b))
	}
	if _, why := l.Acquire(b); why != RefusedRule {
		t.Fatalf("b over limit: %v", why)
	}
	if q, why := l.Acquire(a); why != Granted {
		t.Fatalf("a freed: %v", why)
	} else {
		q.Release()
	}
	p.Release()
	p.Move(a) // after release: no-op
	if _, open, rules := l.Counts(); open != 0 || rules != 0 {
		t.Fatalf("open %d rules %d", open, rules)
	}
}

func TestConcurrentMoveAndRelease(t *testing.T) {
	limiter := New(Limits{Pending: 1, Global: 1, PerRule: 1})
	for range 100 {
		permit, reason := limiter.Acquire(ruleA)
		if reason != Granted {
			t.Fatal(reason)
		}
		var wg sync.WaitGroup
		wg.Go(func() { permit.Move(ruleB) })
		wg.Go(permit.DialDone)
		wg.Go(permit.Release)
		wg.Wait()
		counts(t, limiter, 0, 0, 0)
	}
}

func TestSetLimits(t *testing.T) {
	l := New(Limits{Pending: 9, Global: 9, PerRule: 2})
	rule := netip.MustParsePrefix("fd20::/64")
	a, _ := l.Acquire(rule)
	b, _ := l.Acquire(rule)
	l.SetLimits(Limits{Pending: 9, Global: 9, PerRule: 1})
	a.Release()
	if _, why := l.Acquire(rule); why != RefusedRule {
		t.Fatalf("one held, limit one: %v", why)
	}
	b.Release()
	if _, why := l.Acquire(rule); why != Granted {
		t.Fatalf("none held: %v", why)
	}
}
