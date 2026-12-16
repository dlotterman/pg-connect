package splice

import (
	"context"
	"errors"
	"sync"
	"syscall"
	"time"

	"pg-connect/helper/internal/netstack"
)

// Backoff is the shared retry gate for resource exhaustion (EMFILE, ENFILE,
// ENOBUFS): 10 ms after the first failure, doubling to 1 s, back to nothing
// after a success. Every backend dial waits at the gate first, so a process
// that has run out of descriptors is not hammered by one dial per SYN.
//
// Many dials can fail at once; only the first failure after the gate has
// opened escalates the delay, so n concurrent failures do not mean n doublings.
type Backoff struct {
	mu    sync.Mutex
	delay time.Duration
	until time.Time
	now   func() time.Time
}

const (
	backoffMin = 10 * time.Millisecond
	backoffMax = time.Second
)

func (b *Backoff) clock() time.Time {
	if b.now != nil {
		return b.now()
	}
	return time.Now()
}

// Failed records a resource-exhaustion failure and returns the delay now in
// force.
func (b *Backoff) Failed() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.clock()
	if now.Before(b.until) {
		return b.delay // already waiting; part of the same burst
	}
	switch {
	case b.delay == 0:
		b.delay = backoffMin
	case b.delay < backoffMax:
		b.delay = min(b.delay*2, backoffMax)
	}
	b.until = now.Add(b.delay)
	return b.delay
}

// OK records a success and clears the gate.
func (b *Backoff) OK() {
	b.mu.Lock()
	b.delay, b.until = 0, time.Time{}
	b.mu.Unlock()
}

// Wait blocks until the gate is open or ctx ends.
func (b *Backoff) Wait(ctx context.Context) error {
	for {
		b.mu.Lock()
		d := b.until.Sub(b.clock())
		b.mu.Unlock()
		if d <= 0 {
			return ctx.Err()
		}
		t := time.NewTimer(d)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

// Exhausted reports whether err is the process or the stack running out of
// descriptors or buffers, which clears by itself and is worth retrying.
func Exhausted(err error) bool {
	return errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) ||
		errors.Is(err, syscall.ENOBUFS) || errors.Is(err, netstack.ErrNoBuffers)
}
