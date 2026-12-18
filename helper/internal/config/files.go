package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// MaxFileSize bounds every file the helper reads.
const MaxFileSize = 64 << 10

// euid is replaceable so tests can fake a foreign owner without root.
var euid = os.Geteuid

// ReadFile reads a key, grant, policy or CA file under the contract's rules:
// an absolute path, opened with O_NOFOLLOW (a symlink as the last component
// is refused), a regular file owned by the helper's euid, at most 64 KiB.
// Secret files (key, grant) must be mode 0600 exactly; the others must not be
// group- or world-writable. The checks run on the opened descriptor, so they
// cannot be raced by swapping the path afterwards. O_NOFOLLOW does not cover
// symlinks in directory components of the path; those are the operator's.
//
// Errors name the path and the rule, never the contents.
func ReadFile(path string, secret bool) ([]byte, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("%s: path must be absolute", path)
	}
	// O_NONBLOCK so that a FIFO cannot hang the open; it is refused below.
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		// Linux reports a symlink refused by O_NOFOLLOW as ELOOP, FreeBSD as EMLINK.
		if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EMLINK) {
			return nil, fmt.Errorf("%s: is a symlink (O_NOFOLLOW)", path)
		}
		return nil, fmt.Errorf("%s: %w", path, pathErr(err))
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: not a regular file", path)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != euid() {
		return nil, fmt.Errorf("%s: not owned by the helper's euid (%d)", path, euid())
	}
	perm := fi.Mode().Perm()
	if secret && perm != 0o600 {
		return nil, fmt.Errorf("%s: mode %04o, want 0600", path, perm)
	}
	if !secret && perm&0o022 != 0 {
		return nil, fmt.Errorf("%s: mode %04o is group- or world-writable", path, perm)
	}
	if fi.Size() > MaxFileSize {
		return nil, fmt.Errorf("%s: %d bytes, limit %d", path, fi.Size(), MaxFileSize)
	}
	// The file may grow after the stat: read one byte more than allowed.
	b, err := io.ReadAll(io.LimitReader(f, MaxFileSize+1))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(b) > MaxFileSize {
		return nil, fmt.Errorf("%s: larger than %d bytes", path, MaxFileSize)
	}
	return b, nil
}

func pathErr(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}
