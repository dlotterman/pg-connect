//go:build linux && !amd64 && !arm64

package sandbox

// No allowlist on this architecture: Apply reports seccomp off.
const (
	auditArch = 0
	x32Bit    = 0
)

var archCalls []uintptr
