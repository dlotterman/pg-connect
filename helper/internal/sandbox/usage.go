package sandbox

import (
	"math"
	"runtime"
	"runtime/debug"
)

// Usage is the helper's footprint, for status words 28-33.
type Usage struct {
	MemoryBytes      uint64 // resident set size
	MemoryLimitBytes uint64 // the Go runtime's memory limit
	OpenFiles        uint64
	OpenFilesLimit   uint64
	Goroutines       uint64
	Threads          uint64
}

// ReadUsage samples the helper's footprint. What the system doesn't say is 0.
func ReadUsage() Usage {
	u := Usage{Goroutines: uint64(runtime.NumGoroutine())}
	if lim := debug.SetMemoryLimit(-1); lim > 0 {
		u.MemoryLimitBytes = uint64(lim)
	}
	readProc(&u)
	// The worker refuses a word above 2^63-1 (it reports them as bigint).
	for _, w := range []*uint64{&u.MemoryBytes, &u.MemoryLimitBytes, &u.OpenFiles, &u.OpenFilesLimit, &u.Goroutines, &u.Threads} {
		*w = min(*w, math.MaxInt64)
	}
	return u
}
