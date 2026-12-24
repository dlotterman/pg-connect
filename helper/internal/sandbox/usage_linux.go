package sandbox

import (
	"bufio"
	"bytes"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// readProc reads the resident set and thread count from /proc/self/status,
// and counts the open descriptors. The helper isn't dumpable, but a process
// may always read its own entries.
func readProc(u *Usage) {
	if b, err := os.ReadFile("/proc/self/status"); err == nil {
		sc := bufio.NewScanner(bytes.NewReader(b))
		for sc.Scan() {
			name, val, ok := bytes.Cut(sc.Bytes(), []byte(":"))
			if !ok {
				continue
			}
			fields := bytes.Fields(val)
			if len(fields) == 0 {
				continue
			}
			n, err := strconv.ParseUint(string(fields[0]), 10, 64)
			if err != nil {
				continue
			}
			switch string(name) {
			case "VmRSS":
				u.MemoryBytes = n << 10 // kB
			case "Threads":
				u.Threads = n
			}
		}
	}
	if f, err := os.Open("/proc/self/fd"); err == nil {
		names, _ := f.Readdirnames(-1)
		f.Close()
		if len(names) > 0 {
			u.OpenFiles = uint64(len(names) - 1) // less the one open for reading
		}
	}
	var lim unix.Rlimit
	if unix.Getrlimit(unix.RLIMIT_NOFILE, &lim) == nil {
		u.OpenFilesLimit = lim.Cur
	}
}
