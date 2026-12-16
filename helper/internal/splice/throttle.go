package splice

import (
	"sync"
	"time"
)

// throttle lets one log line through per interval and counts the rest, so a
// flood of refused SYNs cannot flood the server log.
type throttle struct {
	mu         sync.Mutex
	last       time.Time
	suppressed int
}

func (t *throttle) allow() (ok bool, suppressed int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if now := time.Now(); now.Sub(t.last) >= time.Second {
		t.last = now
		s := t.suppressed
		t.suppressed = 0
		return true, s
	}
	t.suppressed++
	return false, 0
}
