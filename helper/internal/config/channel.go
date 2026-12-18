package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// The configuration channel (docs/helper-contract.md section 1) is a
// SOCK_SEQPACKET socket on fd 4. Every message is the header followed by
// NUL-terminated strings: name, value, name, value. The names are the flags of
// `run` without the dashes. A message always carries the whole configuration.
const (
	ConfigHeader     = "PGCC0001"
	MaxConfigMessage = 128 << 10
)

// LaunchArgs is everything a supervised launch puts after the launch word.
// Settings never appear on the command line, where other users can read them.
var LaunchArgs = []string{"--status-fd", "3", "--config-fd", "4"}

const (
	StatusFD = 3
	ConfigFD = 4
)

// CheckLaunch accepts exactly LaunchArgs.
func CheckLaunch(args []string) error {
	if strings.Join(args, " ") != strings.Join(LaunchArgs, " ") {
		return fmt.Errorf("want %s after %s", strings.Join(LaunchArgs, " "), LaunchWord)
	}
	return nil
}

// Encode builds a message from `--name value` pairs (tests and the harness;
// in production the worker builds it).
func Encode(args []string) []byte {
	b := []byte(ConfigHeader)
	for i, a := range args {
		if i%2 == 0 {
			a = strings.TrimPrefix(a, "--")
		}
		b = append(append(b, a...), 0)
	}
	return b
}

// Decode parses one message under the same rules as the flags of `run`.
func Decode(msg []byte) (*Config, error) {
	body, ok := bytes.CutPrefix(msg, []byte(ConfigHeader))
	if !ok {
		return nil, fmt.Errorf("not a %s message", ConfigHeader)
	}
	if len(body) == 0 || body[len(body)-1] != 0 {
		return nil, errors.New("truncated message")
	}
	fields := strings.Split(string(body[:len(body)-1]), "\x00")
	if len(fields)%2 != 0 {
		return nil, errors.New("a name without a value")
	}
	pairs := make([]pair, 0, len(fields)/2)
	for i := 0; i < len(fields); i += 2 {
		pairs = append(pairs, pair{fields[i], fields[i+1]})
	}
	return build(pairs, true)
}

// Channel is the helper's end of fd 4.
type Channel struct {
	fd  int
	buf []byte
}

// TakeChannel validates the inherited descriptor and sets FD_CLOEXEC on it.
func TakeChannel(fd int) (*Channel, error) {
	typ, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_TYPE)
	if err != nil {
		return nil, fmt.Errorf("config fd %d is not a socket: %w", fd, err)
	}
	if typ != unix.SOCK_SEQPACKET {
		return nil, fmt.Errorf("config fd %d is not a SOCK_SEQPACKET socket", fd)
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, unix.FD_CLOEXEC); err != nil {
		return nil, fmt.Errorf("config fd %d: FD_CLOEXEC: %w", fd, err)
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		return nil, fmt.Errorf("config fd %d: %w", fd, err)
	}
	return &Channel{fd: fd, buf: make([]byte, MaxConfigMessage+1)}, nil
}

// ErrInvalid marks a message that arrived but can't be used. The channel stays
// usable after it, unlike after any other error.
var ErrInvalid = errors.New("invalid configuration message")

// Receive waits for the next message, without limit if timeout is negative.
// It returns io.EOF when the worker closed its end.
func (c *Channel) Receive(timeout time.Duration) (*Config, error) {
	deadline := time.Now().Add(timeout)
	for {
		wait := -1
		if timeout >= 0 {
			wait = int(max(0, time.Until(deadline).Milliseconds()))
		}
		n, err := unix.Poll([]unix.PollFd{{Fd: int32(c.fd), Events: unix.POLLIN}}, wait)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, fmt.Errorf("no configuration within %s", timeout)
		}
		n, _, err = unix.Recvfrom(c.fd, c.buf, 0)
		switch {
		case errors.Is(err, unix.EINTR), errors.Is(err, unix.EAGAIN):
			continue
		case errors.Is(err, unix.ECONNRESET):
			return nil, io.EOF
		case err != nil:
			return nil, err
		case n == 0:
			return nil, io.EOF
		case n > MaxConfigMessage:
			return nil, fmt.Errorf("%w: longer than %d bytes", ErrInvalid, MaxConfigMessage)
		}
		cfg, err := Decode(c.buf[:n])
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		return cfg, nil
	}
}

// Updates receives messages until the channel fails, then closes the returned
// channel. Invalid messages are reported to bad and skipped.
func (c *Channel) Updates(bad func(error)) <-chan *Config {
	out := make(chan *Config)
	go func() {
		defer close(out)
		for {
			cfg, err := c.Receive(-1)
			if errors.Is(err, ErrInvalid) {
				bad(err)
				continue
			}
			if err != nil {
				return
			}
			out <- cfg
		}
	}()
	return out
}

// SameTunnel reports whether n differs from c only in settings that a running
// helper can apply: the policy, the limits, the timers and the TLS check.
func (c Config) SameTunnel(n Config) bool {
	for _, x := range []*Config{&c, &n} {
		x.Policy, x.PolicyText = "", ""
		x.RequireTLS = false
		x.MaxConnections, x.MaxPending, x.MaxPerPeer = 0, 0, 0
		x.SetupTimeout, x.DrainTimeout, x.Keepalive = 0, 0, 0
	}
	return c == n
}
