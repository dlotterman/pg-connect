package main

import (
	"context"
	"time"
)

const (
	// The supervisor allows two seconds beyond the configured drain time.
	// Leave half a second for the final status packet and process exit.
	cleanupBudget = 1500 * time.Millisecond
	flushGrace    = 300 * time.Millisecond
	// A planned restart refuses new sessions until the next helper is up, so
	// short transactions may finish and longer ones are cut.
	replaceDrain = time.Second
)

// shutdown returns the same deadline to the optional OAuth server. Waiting
// for each component separately can exceed the supervisor's SIGKILL deadline.
func (l *tunnelLoop) shutdown(code int, runEnded bool, cancelRun context.CancelFunc) time.Time {
	drainUntil := time.Now()
	if code == exitOK {
		drainUntil = drainUntil.Add(l.drainTimeout())
	}
	sessionsClosed := make(chan struct{})
	go func() {
		defer close(sessionsClosed)
		if runEnded {
			// Resets need a reader. With the client gone, unblock writers first.
			_ = l.stack.Close()
		}
		if code == exitOK {
			l.drain(drainUntil)
		} else {
			l.mgr.Close()
		}
	}()

	// A reset can block in the device. Reserve the last 500 ms of cleanup
	// for closing it and joining handlers, including unfinished handshakes.
	cleanupStart := drainUntil
	select {
	case <-sessionsClosed:
		if now := time.Now(); now.Before(drainUntil) {
			cleanupStart = now
		}
	case <-time.After(time.Until(drainUntil.Add(time.Second))):
		l.log.Warn("resets did not drain before shutdown")
	}
	deadline := cleanupStart.Add(cleanupBudget)
	cancelRun()
	clientDone := runEnded
	if !clientDone {
		select {
		case <-l.runErr:
			clientDone = true
		case <-time.After(time.Until(cleanupStart.Add(time.Second))):
			l.log.Warn("closing device before client shutdown completed")
		}
	}

	deviceClosed := make(chan struct{})
	go func() {
		_ = l.stack.Close()
		close(deviceClosed)
	}()
	expired := time.After(time.Until(deadline))
	if !clientDone {
		select {
		case <-l.runErr:
		case <-expired:
			l.log.Warn("client still running at shutdown deadline")
			return deadline
		}
	}
	for _, done := range []<-chan struct{}{sessionsClosed, deviceClosed, l.mgr.Done()} {
		select {
		case <-done:
		case <-expired:
			l.log.Warn("tunnel cleanup exceeded shutdown deadline")
			return deadline
		}
	}
	return deadline
}

func (l *tunnelLoop) drainTimeout() time.Duration {
	if l.quick {
		return min(l.cfg.DrainTimeout, replaceDrain)
	}
	return l.cfg.DrainTimeout
}

func (l *tunnelLoop) drain(until time.Time) {
	l.log.Info("draining", "timeout", l.drainTimeout())
	forced := l.mgr.Drain(time.Until(until))
	l.log.Info("drained", "closed_at_deadline", forced)
	if forced > 0 {
		time.Sleep(flushGrace) // Give the client time to send resets.
	}
}
