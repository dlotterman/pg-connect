package config

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func write(t *testing.T, dir, name string, data []byte, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil { // umask
		t.Fatal(err)
	}
	return p
}

func wantErr(t *testing.T, err error, sub string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), sub) {
		t.Fatalf("err = %v, want containing %q", err, sub)
	}
}

func TestReadFileGuards(t *testing.T) {
	dir := t.TempDir()
	ok := write(t, dir, "key", []byte("secret"), 0o600)
	if b, err := ReadFile(ok, true); err != nil || string(b) != "secret" {
		t.Fatalf("good file: %q %v", b, err)
	}

	_, err := ReadFile("relative/key", true)
	wantErr(t, err, "absolute")

	for _, m := range []os.FileMode{0o640, 0o644, 0o400, 0o700, 0o602} {
		p := write(t, dir, "m"+m.String(), []byte("x"), m)
		_, err := ReadFile(p, true)
		wantErr(t, err, "want 0600")
	}

	// Non-secret files: group/world-writable refused, 0644 and 0600 fine.
	for m, good := range map[os.FileMode]bool{0o644: true, 0o600: true, 0o664: false, 0o646: false} {
		p := write(t, dir, "pol"+m.String(), []byte("x"), m)
		_, err := ReadFile(p, false)
		if good && err != nil || !good && err == nil {
			t.Errorf("mode %v: %v", m, err)
		}
	}

	// Symlink as the last component, even to a good file.
	link := filepath.Join(dir, "link")
	if err := os.Symlink(ok, link); err != nil {
		t.Fatal(err)
	}
	_, err = ReadFile(link, true)
	wantErr(t, err, "symlink")

	// A symlink in a directory component is not O_NOFOLLOW's business.
	dl := filepath.Join(t.TempDir(), "dirlink")
	if err := os.Symlink(dir, dl); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadFile(filepath.Join(dl, "key"), true); err != nil {
		t.Errorf("directory symlink: %v", err)
	}

	// Not a regular file: a directory, and a FIFO (must not hang).
	_, err = ReadFile(dir, false)
	wantErr(t, err, "not a regular file")
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = ReadFile(fifo, true)
	wantErr(t, err, "not a regular file")

	// Oversize: exactly 64 KiB is fine, one byte more is not.
	big := write(t, dir, "big", make([]byte, MaxFileSize), 0o600)
	if _, err := ReadFile(big, true); err != nil {
		t.Errorf("64 KiB file: %v", err)
	}
	big = write(t, dir, "bigger", make([]byte, MaxFileSize+1), 0o600)
	_, err = ReadFile(big, true)
	wantErr(t, err, "limit")

	_, err = ReadFile(filepath.Join(dir, "missing"), true)
	if err == nil {
		t.Fatal("missing file accepted")
	}
}

func TestReadFileOwner(t *testing.T) {
	p := write(t, t.TempDir(), "key", []byte("x"), 0o600)
	old := euid
	defer func() { euid = old }()
	euid = func() int { return old() + 1 }
	_, err := ReadFile(p, true)
	wantErr(t, err, "not owned")
}

func TestErrorsNeverContainContents(t *testing.T) {
	p := write(t, t.TempDir(), "key", []byte("TOP-SECRET-VALUE"), 0o644)
	_, err := ReadFile(p, true)
	if err == nil || strings.Contains(err.Error(), "TOP-SECRET") {
		t.Fatalf("%v", err)
	}
}

func TestSigningKey(t *testing.T) {
	dir := t.TempDir()
	seed := make([]byte, 32)
	for i := range seed {
		seed[i] = byte(i)
	}
	hexSeed := "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f\n"
	for name, data := range map[string][]byte{"raw": seed, "hex": []byte(hexSeed)} {
		c := &Config{KeyFile: write(t, dir, name, data, 0o600)}
		k, err := c.SigningKey()
		if err != nil || len(k) != 64 {
			t.Fatalf("%s: %v", name, err)
		}
		if k[0] != 0 || k[31] != 31 {
			t.Errorf("%s: wrong seed", name)
		}
	}
	c := &Config{KeyFile: write(t, dir, "short", []byte("abcd"), 0o600)}
	if _, err := c.SigningKey(); err == nil {
		t.Fatal("short seed accepted")
	}
}
