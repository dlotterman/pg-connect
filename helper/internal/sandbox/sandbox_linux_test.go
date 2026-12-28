package sandbox

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The sandbox can't be undone, so the test runs a copy of itself as the
// confined process and reads what it found.
const childEnv = "PGC_SANDBOX_CHILD"

func TestSandboxChild(t *testing.T) {
	if os.Getenv(childEnv) == "" {
		t.Skip("runs only as the child of TestSandbox")
	}
	allowed, other := os.Getenv("PGC_ALLOWED_DIR"), os.Getenv("PGC_OTHER_DIR")
	open, closed := listen(t), listen(t)
	r, err := Limit(8)
	if err != nil {
		fmt.Println("limit-error", err)
	}
	r, err = Apply(Plan{ReadDirs: []string{filepath.Join(allowed, "policy")}, TCPConnect: []uint16{port(open)}}, r)
	if errors.Is(err, syscall.ENOTSUP) {
		fmt.Println("skip AllThreadsSyscall needs a build without cgo")
		return
	}
	if err != nil {
		fmt.Println("apply-error", err)
		return
	}
	fmt.Println("report", r.String(), r.LandlockABI)
	say := func(name string, err error) {
		if err == nil {
			fmt.Println("allowed", name)
		} else {
			fmt.Println("denied", name, err)
		}
	}
	_, err = os.ReadFile(filepath.Join(allowed, "policy"))
	say("read-allowed", err)
	_, err = os.ReadFile(filepath.Join(other, "secret"))
	say("read-other", err)
	say("write-allowed", os.WriteFile(filepath.Join(allowed, "new"), []byte("x"), 0o600))
	say("read-proc-self", func() error { _, err := os.ReadFile("/proc/self/status"); return err }())
	say("connect-allowed", dial(open))
	say("connect-other", dial(closed))
	say("exec", exec.Command("/bin/true").Run())
	_, err = unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW, unix.NETLINK_ROUTE)
	say("socket-netlink", err)
	_, err = unix.Socket(unix.AF_INET6, unix.SOCK_STREAM, 0)
	say("socket-inet6", err)
	// A new Unix socket could reach PostgreSQL's own socket, so the filter refuses it.
	_, err = unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	say("socket-unix", err)
	_, err = unix.Mmap(-1, 0, 4096, unix.PROT_READ|unix.PROT_EXEC, unix.MAP_PRIVATE|unix.MAP_ANON)
	say("mmap-exec", err)
	say("unshare-user", unix.Unshare(unix.CLONE_NEWUSER))
	// CLONE_FS makes the kernel itself refuse this with EINVAL, so nothing forks
	// if the filter lets it through; the filter answers EPERM first.
	_, _, e := unix.RawSyscall(unix.SYS_CLONE, unix.CLONE_NEWUSER|unix.CLONE_FS|uintptr(unix.SIGCHLD), 0, 0)
	if e != unix.EPERM {
		fmt.Println("allowed clone-newuser", e)
	} else {
		fmt.Println("denied clone-newuser", e)
	}
	say("ptrace", errnoErr(func() syscall.Errno {
		_, _, e := unix.RawSyscall6(unix.SYS_PTRACE, unix.PTRACE_ATTACH, uintptr(os.Getppid()), 0, 0, 0, 0)
		return e
	}()))
	say("signal-parent", unix.Kill(os.Getppid(), 0))
	// The runtime still works: many goroutines on new threads, timers, the collector,
	// and signals between the helper's own threads.
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			runtime.LockOSThread()
			b := make([]byte, 1<<20)
			time.Sleep(5 * time.Millisecond)
			_ = b
		}()
	}
	wg.Wait()
	runtime.GC()
	say("thread-signals", signalThreads())
	u := ReadUsage()
	fmt.Println("usage", u.MemoryBytes > 0, u.OpenFiles > 0, u.Threads > 0, u.MemoryLimitBytes == uint64(MemoryLimit(8)))
	fmt.Println("done")
}

func TestSandbox(t *testing.T) {
	if os.Getenv(childEnv) != "" {
		t.Skip("child")
	}
	allowed, other := t.TempDir(), t.TempDir()
	for _, f := range []string{filepath.Join(allowed, "policy"), filepath.Join(other, "secret")} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestSandboxChild$", "-test.v", "-test.count=1")
	cmd.Env = append(os.Environ(), childEnv+"=1", "PGC_ALLOWED_DIR="+allowed, "PGC_OTHER_DIR="+other)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
	got := map[string]string{}
	var report string
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		switch {
		case len(f) >= 2 && (f[0] == "allowed" || f[0] == "denied"):
			got[f[1]] = f[0]
		case len(f) >= 1 && f[0] == "report":
			report = sc.Text()
		case len(f) >= 1 && f[0] == "skip":
			t.Skip(sc.Text())
		case len(f) >= 1 && (f[0] == "apply-error" || f[0] == "limit-error"):
			t.Fatalf("%s", sc.Text())
		case len(f) == 5 && f[0] == "usage":
			if strings.Join(f[1:], " ") != "true true true true" {
				t.Errorf("usage under the sandbox: %s", sc.Text())
			}
		}
	}
	if !strings.Contains(string(out), "done") {
		t.Fatalf("the child did not finish:\n%s", out)
	}
	t.Log(report)
	landlock := strings.Contains(report, "landlock-fs")
	want := map[string]string{
		"read-allowed": "allowed", "read-proc-self": "allowed", "connect-allowed": "allowed",
		"socket-inet6": "allowed", "thread-signals": "allowed",
		"exec": "denied", "socket-netlink": "denied", "socket-unix": "denied", "mmap-exec": "denied", "unshare-user": "denied",
		"clone-newuser": "denied", "ptrace": "denied",
	}
	if landlock {
		want["read-other"], want["write-allowed"] = "denied", "denied"
	}
	if strings.Contains(report, "landlock-net") {
		want["connect-other"] = "denied"
	}
	if !strings.Contains(report, "seccomp") {
		t.Fatalf("no seccomp filter: %s", report)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %q, want %q", k, got[k], v)
		}
	}
	if t.Failed() {
		t.Logf("child output:\n%s", out)
	}
}

func listen(t *testing.T) net.Listener {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	return ln
}

func port(ln net.Listener) uint16 { return uint16(ln.Addr().(*net.TCPAddr).Port) }

func dial(ln net.Listener) error {
	c, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err == nil {
		c.Close()
	}
	return err
}

func errnoErr(e syscall.Errno) error {
	if e == 0 {
		return nil
	}
	return e
}

// signalThreads sends signal 0 to every other thread of the process.
func signalThreads() error {
	ents, err := os.ReadDir("/proc/self/task")
	if err != nil {
		return err
	}
	for _, e := range ents {
		tid, _ := strconv.Atoi(e.Name())
		if tid == unix.Gettid() {
			continue
		}
		if err := unix.Tgkill(unix.Getpid(), tid, 0); err != nil && !errors.Is(err, unix.ESRCH) {
			return fmt.Errorf("thread %d: %w", tid, err)
		}
	}
	return nil
}

// TestReadPaths checks what the Landlock rules allow for each kind of file.
func TestReadPaths(t *testing.T) {
	dir, target := t.TempDir(), t.TempDir()
	plain := filepath.Join(dir, "resolv.conf")
	real := filepath.Join(target, "stub-resolv.conf")
	link := filepath.Join(dir, "link.conf")
	for _, f := range []string{plain, real} {
		if err := os.WriteFile(f, []byte("nameserver ::1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	got := readPaths([]string{plain, link, filepath.Join(dir, "missing")}, []string{filepath.Join(target, "policy")})
	// A plain file and a link to a file stand for their directories; the policy file's
	// directory is the link target's, so it appears once.
	want := []string{dir, target}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("readPaths: %v, want %v", got, want)
	}
	// A container runtime mounts its resolver file on its own; then only that file is allowed.
	if mountPoint("/etc/resolv.conf") {
		if got := readPaths([]string{"/etc/resolv.conf"}, nil); fmt.Sprint(got) != "[/etc/resolv.conf]" {
			t.Errorf("mounted resolv.conf: %v", got)
		}
	} else {
		t.Log("/etc/resolv.conf is not a mount point here")
	}
	if mountPoint(plain) {
		t.Errorf("%s is not a mount point", plain)
	}
}
