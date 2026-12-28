// Package sandbox confines the helper once it has read its files. It sets
// fixed resource ceilings, and then, where the kernel offers them, forbids new
// privileges, confines files, TCP ports and signals with Landlock, and
// limits system calls to an allowlist with seccomp. docs/security.md explains
// each step and what it protects.
package sandbox

import (
	"strings"
)

// Plan says what the helper still needs once it runs.
type Plan struct {
	// ReadDirs are directories whose files the helper reads while it runs: the
	// resolver's configuration, and the policy and grant files of a setup in
	// files. Each one is given as a file or directory path; a file stands for
	// the directory it is in, so that a file replaced by a rename stays readable.
	// Paths that don't exist are skipped.
	ReadDirs []string
	// ReadFiles are the resolver's files. A file that can't be replaced by a
	// rename, such as a container's bind mount, is allowed alone. A symbolic link
	// allows the directory of its target, such as the resolver's own directory
	// under /run. Any other file allows its directory, as in ReadDirs.
	ReadFiles []string
	// TCPConnect lists the TCP ports the helper may connect to.
	TCPConnect []uint16
	// AnyTCP leaves TCP unconfined. The OAuth verifier needs it: the issuer's
	// keys and a proxy can be on any port.
	AnyTCP bool
	// Off applies the resource ceilings only.
	Off bool
}

// Report says what Apply did. Word packs it into one status word
// (docs/helper-contract.md section 2).
type Report struct {
	NoNewPrivs    bool
	NotDumpable   bool
	LandlockABI   int // 0 when the kernel has no Landlock
	LandlockFS    bool
	LandlockNet   bool
	LandlockScope bool
	Seccomp       bool
}

// Bits of Report.Word.
const (
	BitNoNewPrivs    = 1 << 0
	BitNotDumpable   = 1 << 1
	BitLandlockFS    = 1 << 2
	BitLandlockNet   = 1 << 3
	BitLandlockScope = 1 << 4
	BitSeccomp       = 1 << 5
	abiShift         = 8
)

// Word is the report as status word 34: flag bits 0-5, the Landlock ABI in bits 8-15.
func (r Report) Word() uint64 {
	var w uint64
	for _, b := range []struct {
		on  bool
		bit uint64
	}{
		{r.NoNewPrivs, BitNoNewPrivs}, {r.NotDumpable, BitNotDumpable}, {r.LandlockFS, BitLandlockFS},
		{r.LandlockNet, BitLandlockNet}, {r.LandlockScope, BitLandlockScope}, {r.Seccomp, BitSeccomp},
	} {
		if b.on {
			w |= b.bit
		}
	}
	return w | uint64(min(r.LandlockABI, 255))<<abiShift
}

// String lists what is on, for the log: "seccomp landlock-fs ...", or "none".
func (r Report) String() string {
	var on []string
	for _, f := range []struct {
		on   bool
		name string
	}{
		{r.Seccomp, "seccomp"}, {r.LandlockFS, "landlock-fs"}, {r.LandlockNet, "landlock-net"},
		{r.LandlockScope, "landlock-scope"}, {r.NoNewPrivs, "no-new-privs"}, {r.NotDumpable, "not-dumpable"},
	} {
		if f.on {
			on = append(on, f.name)
		}
	}
	if len(on) == 0 {
		return "none"
	}
	return strings.Join(on, " ")
}

// Memory the helper is allowed: a base for the runtime, the tunnel and the
// packet queue, and a share per session for its TCP buffers in the userspace
// stack (1 MiB each way, see netstack.BufferSize) and its two copy buffers.
const (
	BaseMemory    = 64 << 20
	SessionMemory = 2<<20 + 512<<10
)

// MemoryLimit is the Go runtime's memory limit for maxConns sessions.
func MemoryLimit(maxConns int) int64 { return BaseMemory + int64(maxConns)*SessionMemory }

// MaxThreads bounds the helper's OS threads. Sockets use the runtime's poller,
// so threads stay near GOMAXPROCS; past this the runtime stops the helper.
const MaxThreads = 512

// MaxFiles is the helper's descriptor limit: the largest max-connections and
// max-pending (1024 each, one backend socket per session or dial) and room for
// the tunnel, the resolver and the two channels to the worker.
const MaxFiles = 1024 + 1024 + 128

// OOMScoreAdj makes the kernel's OOM killer choose the helper before any
// PostgreSQL process. The worker restarts a killed helper; a killed backend
// makes the postmaster restart every session.
const OOMScoreAdj = 1000
