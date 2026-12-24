//go:build !linux

package sandbox

// Limit sets no ceilings on this system yet.
func Limit(maxConns int) (Report, error) { return Report{}, nil }

// SetMemory does nothing on this system yet.
func SetMemory(maxConns int) {}

// Apply does nothing on this system yet: FreeBSD would need Capsicum.
func Apply(p Plan, r Report) (Report, error) { return r, nil }
