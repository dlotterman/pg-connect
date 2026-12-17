// Package admission limits concurrent backend dials and open sessions.
//
// Acquire checks the pending, global and per-rule limits together at SYN
// time. Callers defer Release as soon as they acquire a permit. DialDone
// frees the pending slot earlier, when the backend dial finishes.
package admission

import (
	"net/netip"
	"sync"
	"sync/atomic"
)

type Reason int

const (
	Granted Reason = iota
	RefusedPending
	RefusedGlobal
	RefusedRule
)

func (r Reason) String() string {
	return [...]string{"granted", "pending limit", "global limit", "per-peer limit"}[r]
}

type Limits struct{ Pending, Global, PerRule int }

type Limiter struct {
	mu      sync.Mutex
	lim     Limits
	pending int
	open    int
	rules   map[netip.Prefix]int

	refused [4]atomic.Uint64 // indexed by Reason
}

func New(limits Limits) *Limiter {
	return &Limiter{lim: limits, rules: make(map[netip.Prefix]int)}
}

// SetLimits replaces the limits. Permits already held stay valid, so a count
// can be above a lowered limit; new requests are refused until it falls below.
func (l *Limiter) SetLimits(limits Limits) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lim = limits
}

// A Permit belongs to one connection attempt. Keep the pointer returned by
// Acquire. The limiter's mutex protects both the permit and its counters.
type Permit struct {
	limiter *Limiter
	rule    netip.Prefix
	pending bool
	open    bool
}

// Acquire takes pending, global and rule permits, or none. The rule is the
// policy rule's prefix.
func (l *Limiter) Acquire(rule netip.Prefix) (*Permit, Reason) {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case l.pending >= l.lim.Pending:
		l.refused[RefusedPending].Add(1)
		return nil, RefusedPending
	case l.open >= l.lim.Global:
		l.refused[RefusedGlobal].Add(1)
		return nil, RefusedGlobal
	case l.rules[rule] >= l.lim.PerRule:
		l.refused[RefusedRule].Add(1)
		return nil, RefusedRule
	}
	l.pending++
	l.open++
	l.rules[rule]++
	return &Permit{limiter: l, rule: rule, pending: true, open: true}, Granted
}

// DialDone releases the pending slot once, even if the dial failed.
func (p *Permit) DialDone() {
	p.limiter.mu.Lock()
	defer p.limiter.mu.Unlock()
	p.dialDoneLocked()
}

func (p *Permit) dialDoneLocked() {
	if p.pending {
		p.pending = false
		p.limiter.pending--
	}
}

// Release returns all remaining slots. Repeated calls have no effect.
func (p *Permit) Release() {
	l := p.limiter
	l.mu.Lock()
	defer l.mu.Unlock()
	if !p.open {
		return
	}
	p.dialDoneLocked()
	p.open = false
	l.open--
	l.removeRuleLocked(p.rule)
}

// Move charges a surviving session to its new rule after a policy reload.
// Merging rules can put the new rule over its limit. Keep existing sessions
// and refuse new ones until the count falls below the limit.
func (p *Permit) Move(rule netip.Prefix) {
	l := p.limiter
	l.mu.Lock()
	defer l.mu.Unlock()
	if !p.open || p.rule == rule {
		return
	}
	l.removeRuleLocked(p.rule)
	l.rules[rule]++
	p.rule = rule
}

func (l *Limiter) removeRuleLocked(rule netip.Prefix) {
	l.rules[rule]--
	if l.rules[rule] == 0 {
		delete(l.rules, rule)
	}
}

// RuleCount returns the permits held against one rule.
func (l *Limiter) RuleCount(rule netip.Prefix) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rules[rule]
}

// Refused returns the cumulative refusals for a reason.
func (l *Limiter) Refused(r Reason) uint64 { return l.refused[r].Load() }

// Counts is a snapshot: pending dials, held global permits and the number of
// rules that hold any permit.
func (l *Limiter) Counts() (pending, open, rules int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.pending, l.open, len(l.rules)
}
