package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// Limit sets the resource ceilings. It is safe to call once, early. Each step
// that fails is returned in the error, and the others still run.
func Limit(maxConns int) (Report, error) {
	var r Report
	var errs []error
	// No core file: the helper holds the device key in memory.
	if err := unix.Setrlimit(unix.RLIMIT_CORE, &unix.Rlimit{}); err != nil {
		errs = append(errs, fmt.Errorf("RLIMIT_CORE: %w", err))
	}
	// Before PR_SET_DUMPABLE: once the helper isn't dumpable, its /proc files
	// belong to root and it can no longer write its own OOM score.
	if err := raiseOOMScore(); err != nil {
		errs = append(errs, fmt.Errorf("oom_score_adj: %w", err))
	}
	// Not dumpable: no other process of the server's user can ptrace the
	// helper or read its memory, including a backend that runs untrusted code.
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		errs = append(errs, fmt.Errorf("PR_SET_DUMPABLE: %w", err))
	} else {
		r.NotDumpable = true
	}
	var nf unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &nf); err == nil {
		lim := min(nf.Max, MaxFiles)
		if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &unix.Rlimit{Cur: lim, Max: lim}); err != nil {
			errs = append(errs, fmt.Errorf("RLIMIT_NOFILE: %w", err))
		}
	}
	debug.SetMaxThreads(MaxThreads)
	SetMemory(maxConns)
	return r, errors.Join(errs...)
}

// SetMemory sets the runtime's memory limit for maxConns sessions. The worker
// can change max-connections without a restart, so this follows it.
func SetMemory(maxConns int) { debug.SetMemoryLimit(MemoryLimit(maxConns)) }

func raiseOOMScore() error {
	b, err := os.ReadFile("/proc/self/oom_score_adj")
	if err != nil {
		return err
	}
	if cur, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && cur >= OOMScoreAdj {
		return nil
	}
	return os.WriteFile("/proc/self/oom_score_adj", []byte(strconv.Itoa(OOMScoreAdj)), 0)
}

// Apply confines the helper as p says, as far as the kernel allows, and
// reports what it did. A kernel without Landlock or seccomp is not an error:
// the report says so. Apply must run once, after every file the helper reads
// only at start has been read, and before the tunnel starts.
func Apply(p Plan, r Report) (Report, error) {
	if p.Off {
		return r, nil
	}
	// Every thread, now and later, keeps this. Landlock and an unprivileged
	// seccomp filter need it.
	if _, _, e := syscall.AllThreadsSyscall(unix.SYS_PRCTL, unix.PR_SET_NO_NEW_PRIVS, 1, 0); e != 0 {
		return r, fmt.Errorf("PR_SET_NO_NEW_PRIVS: %w", e)
	}
	r.NoNewPrivs = true
	if err := landlock(p, &r); err != nil {
		return r, fmt.Errorf("landlock: %w", err)
	}
	switch err := installSeccomp(); {
	case errors.Is(err, errNoSeccomp), errors.Is(err, unix.ENOSYS):
		// No allowlist for this architecture, or no seccomp in the kernel.
	case err != nil:
		return r, fmt.Errorf("seccomp: %w", err)
	default:
		r.Seccomp = true
	}
	return r, nil
}

// Landlock access rights by the ABI that introduced them.
const (
	fsABI1 = unix.LANDLOCK_ACCESS_FS_EXECUTE | unix.LANDLOCK_ACCESS_FS_WRITE_FILE | unix.LANDLOCK_ACCESS_FS_READ_FILE |
		unix.LANDLOCK_ACCESS_FS_READ_DIR | unix.LANDLOCK_ACCESS_FS_REMOVE_DIR | unix.LANDLOCK_ACCESS_FS_REMOVE_FILE |
		unix.LANDLOCK_ACCESS_FS_MAKE_CHAR | unix.LANDLOCK_ACCESS_FS_MAKE_DIR | unix.LANDLOCK_ACCESS_FS_MAKE_REG |
		unix.LANDLOCK_ACCESS_FS_MAKE_SOCK | unix.LANDLOCK_ACCESS_FS_MAKE_FIFO | unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK |
		unix.LANDLOCK_ACCESS_FS_MAKE_SYM
	fsABI2 = fsABI1 | unix.LANDLOCK_ACCESS_FS_REFER
	fsABI3 = fsABI2 | unix.LANDLOCK_ACCESS_FS_TRUNCATE
	fsABI5 = fsABI3 | unix.LANDLOCK_ACCESS_FS_IOCTL_DEV
	netTCP = unix.LANDLOCK_ACCESS_NET_BIND_TCP | unix.LANDLOCK_ACCESS_NET_CONNECT_TCP

	ruleNetPort = 2 // LANDLOCK_RULE_NET_PORT
)

// The kernel's struct landlock_ruleset_attr, up to the scoped field (ABI 6).
// The size passed tells the kernel which fields are present.
type rulesetAttr struct{ fs, net, scoped uint64 }

// struct landlock_net_port_attr.
type netPortAttr struct{ allowed, port uint64 }

func landlock(p Plan, r *Report) error {
	abi, _, e := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if e != 0 {
		// ENOSYS: no Landlock in the kernel; EOPNOTSUPP: built in but turned off.
		return nil
	}
	r.LandlockABI = int(abi)
	attr := rulesetAttr{fs: fsABI1}
	size := uintptr(8)
	switch {
	case abi >= 5:
		attr.fs = fsABI5
	case abi >= 3:
		attr.fs = fsABI3
	case abi >= 2:
		attr.fs = fsABI2
	}
	if abi >= 4 && !p.AnyTCP {
		attr.net = netTCP
		size = 16
	}
	// Signal scoping only from ABI 7. Some kernels with ABI 6 refuse signals
	// between the threads of one process under it, and the Go runtime signals
	// its own threads to preempt goroutines. (6.12.115 allowed them.)
	if abi >= 7 {
		attr.scoped = unix.LANDLOCK_SCOPE_ABSTRACT_UNIX_SOCKET | unix.LANDLOCK_SCOPE_SIGNAL
		size = 24
	} else if abi >= 6 {
		attr.scoped = unix.LANDLOCK_SCOPE_ABSTRACT_UNIX_SOCKET
		size = 24
	}
	fd, _, e := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafePointer(&attr)), size, 0)
	if e != 0 {
		return fmt.Errorf("create ruleset: %w", e)
	}
	defer unix.Close(int(fd))

	for _, path := range readPaths(p.ReadFiles, p.ReadDirs) {
		if err := addPath(int(fd), path, unix.LANDLOCK_ACCESS_FS_READ_FILE); err != nil {
			return err
		}
	}
	// The helper reads its own memory and descriptor counts for the status packet.
	if err := addPath(int(fd), "/proc/self", unix.LANDLOCK_ACCESS_FS_READ_FILE|unix.LANDLOCK_ACCESS_FS_READ_DIR); err != nil {
		return err
	}
	if attr.net != 0 {
		// Port 0 lets a backend dial bind its loopback source to an ephemeral port.
		rules := []netPortAttr{{unix.LANDLOCK_ACCESS_NET_BIND_TCP, 0}}
		for _, port := range p.TCPConnect {
			rules = append(rules, netPortAttr{unix.LANDLOCK_ACCESS_NET_CONNECT_TCP, uint64(port)})
		}
		for i := range rules {
			if _, _, e := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, fd, ruleNetPort, uintptr(unsafePointer(&rules[i])), 0, 0, 0); e != 0 {
				return fmt.Errorf("port rule %d: %w", rules[i].port, e)
			}
		}
	}
	if _, _, e := syscall.AllThreadsSyscall(unix.SYS_LANDLOCK_RESTRICT_SELF, fd, 0, 0); e != 0 {
		return fmt.Errorf("restrict self: %w", e)
	}
	r.LandlockFS = true
	r.LandlockNet = attr.net != 0
	r.LandlockScope = attr.scoped != 0
	return nil
}

// readPaths resolves each path to what the rules allow, without duplicates: a
// file of files alone when it is a mount point, which a rename can't replace;
// otherwise the directory each path stands for (see Plan).
func readPaths(files, dirs []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, p := range files {
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			continue
		}
		if st, err := os.Stat(real); err != nil || st.IsDir() {
			continue
		}
		if real == filepath.Clean(p) && mountPoint(real) {
			add(real)
		} else {
			add(filepath.Dir(real))
		}
	}
	for _, p := range dirs {
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			continue
		}
		if st, err := os.Stat(real); err != nil {
			continue
		} else if !st.IsDir() {
			real = filepath.Dir(real)
		}
		add(real)
	}
	return out
}

// mountPoint reports whether path is mounted on its own, as a container runtime
// mounts /etc/resolv.conf and /etc/hosts. False when the kernel can't say.
func mountPoint(path string) bool {
	var f, d unix.Statx_t
	flags := unix.AT_SYMLINK_NOFOLLOW | unix.AT_NO_AUTOMOUNT
	if unix.Statx(unix.AT_FDCWD, path, flags, unix.STATX_MNT_ID, &f) != nil ||
		unix.Statx(unix.AT_FDCWD, filepath.Dir(path), flags, unix.STATX_MNT_ID, &d) != nil ||
		f.Mask&d.Mask&unix.STATX_MNT_ID == 0 {
		return false
	}
	return f.Mnt_id != d.Mnt_id
}

func addPath(rulesetFD int, path string, access uint64) error {
	dir, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer unix.Close(dir)
	attr := unix.LandlockPathBeneathAttr{Allowed_access: access, Parent_fd: int32(dir)}
	if _, _, e := unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, uintptr(rulesetFD), unix.LANDLOCK_RULE_PATH_BENEATH,
		uintptr(unsafePointer(&attr)), 0, 0, 0); e != 0 {
		return fmt.Errorf("path rule %s: %w", path, e)
	}
	return nil
}
