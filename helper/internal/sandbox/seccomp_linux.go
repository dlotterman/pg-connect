package sandbox

import (
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/unix"
)

func unsafePointer[T any](p *T) unsafe.Pointer { return unsafe.Pointer(p) }

// errNoSeccomp means this architecture has no allowlist, or the kernel has no seccomp.
var errNoSeccomp = errors.New("no system call allowlist for this architecture")

// Offsets in struct seccomp_data.
const (
	offNR   = 0
	offArch = 4
	offArgs = 16 // args[0]; each is 8 bytes, its low half first on a little-endian machine
)

// Return values. A system call off the list fails with EPERM, so the helper
// logs an error rather than dying in the middle of a session. A foreign
// architecture is never legitimate, and kills the process.
const (
	retAllow = unix.SECCOMP_RET_ALLOW
	retDeny  = unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)
	retKill  = unix.SECCOMP_RET_KILL_PROCESS
)

// Namespace flags that clone(2) may not use: no new user, mount, network or
// other namespace, which would expose more of the kernel.
const cloneNamespaces = unix.CLONE_NEWNS | unix.CLONE_NEWUTS | unix.CLONE_NEWIPC | unix.CLONE_NEWUSER |
	unix.CLONE_NEWPID | unix.CLONE_NEWNET | unix.CLONE_NEWCGROUP | unix.CLONE_NEWTIME

// commonCalls are the system calls the helper makes once it runs, on every
// architecture. They come from tracing the helper through the end-to-end
// suites (docs/security.md says how to repeat that), plus the runtime's calls
// for rare paths: thread exit, unmapping, and the crash path. Calls with
// arguments worth checking are in filter, not here.
var commonCalls = []uintptr{
	// Go runtime: memory, threads, signals, time, scheduling.
	unix.SYS_MADVISE, unix.SYS_MUNMAP, unix.SYS_FUTEX, unix.SYS_NANOSLEEP, unix.SYS_CLOCK_NANOSLEEP,
	unix.SYS_CLOCK_GETTIME, unix.SYS_GETTIMEOFDAY, unix.SYS_SCHED_YIELD, unix.SYS_SCHED_GETAFFINITY,
	unix.SYS_RT_SIGACTION, unix.SYS_RT_SIGPROCMASK, unix.SYS_RT_SIGRETURN, unix.SYS_SIGALTSTACK,
	unix.SYS_GETPID, unix.SYS_GETTID, unix.SYS_EXIT, unix.SYS_EXIT_GROUP, unix.SYS_RESTART_SYSCALL,
	unix.SYS_GETRANDOM, unix.SYS_UNAME, unix.SYS_GETRLIMIT, unix.SYS_GETEUID, unix.SYS_GETUID,
	// The poller.
	unix.SYS_EPOLL_PWAIT, unix.SYS_EPOLL_CTL, unix.SYS_EPOLL_CREATE1, unix.SYS_EVENTFD2, unix.SYS_PPOLL,
	// Descriptors and files (Landlock decides which files).
	unix.SYS_READ, unix.SYS_WRITE, unix.SYS_READV, unix.SYS_WRITEV, unix.SYS_PREAD64, unix.SYS_CLOSE,
	unix.SYS_OPENAT, unix.SYS_FCNTL, unix.SYS_FSTAT, unix.SYS_NEWFSTATAT, unix.SYS_LSEEK,
	unix.SYS_GETDENTS64, unix.SYS_READLINKAT, unix.SYS_UNLINKAT,
	// Sockets: the tunnel (UDP and TCP), the backend dials, DNS, the two
	// channels to the worker, and the OAuth socket.
	unix.SYS_CONNECT, unix.SYS_BIND, unix.SYS_LISTEN, unix.SYS_ACCEPT4, unix.SYS_SHUTDOWN,
	unix.SYS_GETSOCKOPT, unix.SYS_SETSOCKOPT, unix.SYS_GETSOCKNAME, unix.SYS_GETPEERNAME,
	unix.SYS_SENDTO, unix.SYS_RECVFROM, unix.SYS_SENDMSG, unix.SYS_RECVMSG, unix.SYS_SENDMMSG, unix.SYS_RECVMMSG,
}

// filter builds the program: check the architecture, refuse the x32 numbers
// on amd64, then allow each listed call. Some calls are allowed only with
// some arguments:
//
//   - clone only makes threads, never a process or a namespace;
//   - socket only makes Internet sockets (the OAuth socket is made before this);
//   - mmap and mprotect never make memory executable;
//   - kill and tgkill only signal the helper itself;
//   - prlimit64 only reads limits.
//
// Every other call fails with EPERM.
func filter(pid uint32) ([]unix.SockFilter, error) {
	if auditArch == 0 {
		return nil, errNoSeccomp
	}
	stmt := func(code uint16, k uint32) unix.SockFilter { return unix.SockFilter{Code: code, K: k} }
	jump := func(code uint16, k uint32, jt, jf uint8) unix.SockFilter {
		return unix.SockFilter{Code: code, Jt: jt, Jf: jf, K: k}
	}
	const (
		ld   = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
		jeq  = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
		jge  = unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K
		jset = unix.BPF_JMP | unix.BPF_JSET | unix.BPF_K
		ret  = unix.BPF_RET | unix.BPF_K
	)
	allow, deny := stmt(ret, retAllow), stmt(ret, retDeny)
	p := []unix.SockFilter{
		stmt(ld, offArch),
		jump(jeq, auditArch, 1, 0),
		stmt(ret, retKill),
		stmt(ld, offNR),
	}
	if x32Bit != 0 {
		p = append(p, jump(jge, x32Bit, 0, 1), deny)
	}
	// Each call has a block: compare the number, skip the block if it differs,
	// check the arguments, return. Blocks end by loading the number again, so
	// jumps stay short whatever the length of the list.
	block := func(nr uintptr, body ...unix.SockFilter) {
		p = append(p, jump(jeq, uint32(nr), 0, uint8(len(body))))
		p = append(p, body...)
		if len(body) > 1 {
			p = append(p, stmt(ld, offNR))
		}
	}
	argLo := func(i int) uint32 { return offArgs + uint32(i)*8 }
	for _, nr := range allowed() {
		block(nr, allow)
	}
	block(unix.SYS_CLONE,
		stmt(ld, argLo(0)),
		jump(jset, cloneNamespaces, 2, 0),
		jump(jset, unix.CLONE_THREAD, 0, 1),
		allow, deny)
	block(unix.SYS_SOCKET,
		stmt(ld, argLo(0)),
		jump(jeq, unix.AF_INET, 2, 0),
		jump(jeq, unix.AF_INET6, 1, 0),
		deny, allow)
	for _, nr := range []uintptr{unix.SYS_MMAP, unix.SYS_MPROTECT} {
		block(nr,
			stmt(ld, argLo(2)),
			jump(jset, unix.PROT_EXEC, 0, 1),
			deny, allow)
	}
	for _, nr := range []uintptr{unix.SYS_KILL, unix.SYS_TGKILL} {
		block(nr,
			stmt(ld, argLo(0)),
			jump(jeq, pid, 0, 1),
			allow, deny)
	}
	block(unix.SYS_PRLIMIT64, // the new limit, a pointer, must be NULL
		stmt(ld, argLo(2)),
		jump(jeq, 0, 0, 2),
		stmt(ld, argLo(2)+4),
		jump(jeq, 0, 1, 0),
		deny, allow)
	p = append(p, deny)
	if len(p) > unix.BPF_MAXINSNS {
		return nil, fmt.Errorf("filter has %d instructions", len(p))
	}
	return p, nil
}

func installSeccomp() error {
	prog, err := filter(uint32(unix.Getpid()))
	if err != nil {
		return err
	}
	fprog := unix.SockFprog{Len: uint16(len(prog)), Filter: &prog[0]}
	// TSYNC puts every thread of the helper under the filter.
	r1, _, e := unix.Syscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, unix.SECCOMP_FILTER_FLAG_TSYNC,
		uintptr(unsafe.Pointer(&fprog)))
	switch {
	case e == unix.EINVAL:
		// A kernel built without seccomp refuses PR_GET_SECCOMP too. Otherwise
		// the kernel refused this filter, which is a bug here, not a missing layer.
		if _, _, e2 := unix.Syscall(unix.SYS_PRCTL, unix.PR_GET_SECCOMP, 0, 0); e2 == unix.EINVAL {
			return errNoSeccomp
		}
		return e
	case e != 0:
		return e
	case r1 != 0:
		// With TSYNC, a positive result is a thread that could not take the filter.
		return fmt.Errorf("thread %d could not take the filter", r1)
	}
	return nil
}

// allowed is the list for this architecture, without duplicates.
func allowed() []uintptr {
	seen := map[uintptr]bool{}
	var out []uintptr
	for _, nr := range append(append([]uintptr{}, commonCalls...), archCalls...) {
		if !seen[nr] {
			seen[nr] = true
			out = append(out, nr)
		}
	}
	return out
}
