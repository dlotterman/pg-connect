package config

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestCheckLaunch(t *testing.T) {
	if err := CheckLaunch([]string{"--status-fd", "3", "--config-fd", "4"}); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{nil, {"--status-fd", "3"}, {"--status-fd", "3", "--config-fd", "5"},
		{"--status-fd", "3", "--config-fd", "4", "--vpc", "n/v"}} {
		if CheckLaunch(args) == nil {
			t.Errorf("accepted %q", args)
		}
	}
}

func TestDecode(t *testing.T) {
	c, err := Decode(Encode(base("--max-connections", "7")))
	if err != nil || c.MaxConnections != 7 || c.VPC != "ns/vpc" || c.KeyFile != "/etc/k" {
		t.Fatalf("%v %+v", err, c)
	}
	good := string(Encode(base()))
	for name, msg := range map[string]string{
		"empty":           "",
		"header only":     ConfigHeader,
		"other header":    "PGCC0002" + good[len(ConfigHeader):],
		"cut short":       good[:len(good)-1],
		"odd":             good + "http\x00",
		"empty value":     good + "http\x00\x00",
		"empty name":      good + "\x00x\x00",
		"unknown":         good + "frobnicate\x001\x00",
		"twice":           good + "vpc\x00n/v\x00",
		"run-only option": good + "log-level\x00debug\x00",
	} {
		if _, err := Decode([]byte(msg)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// The worker can send the key and the policy themselves. `run` can't: they would
// be on its command line.
func TestInlineKeyAndPolicy(t *testing.T) {
	seed := strings.Repeat("ab", 32)
	args := []string{"--authority", "a", "--vpc", "n/v", "--policy-text", "# none\nfd20::/64 127.0.1.1\n", "--key", seed}
	c, err := Decode(Encode(args))
	if err != nil {
		t.Fatal(err)
	}
	if p, err := c.ReadPolicy(); err != nil || !strings.Contains(string(p), "fd20::/64") {
		t.Fatalf("%q %v", p, err)
	}
	if k, err := c.SigningKey(); err != nil || k.Seed()[0] != 0xab {
		t.Fatal(err)
	}
	if _, err := Parse(args); err == nil || strings.Contains(err.Error(), seed) {
		t.Fatalf("on the command line: %v", err)
	}
	bad := strings.Repeat("xy", 32)
	for name, extra := range map[string][]string{
		"two keys":     {"--key-file", "/k"},
		"two policies": {"--policy", "/p"},
	} {
		if _, err := Decode(Encode(append(args[:len(args):len(args)], extra...))); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	args[len(args)-1] = bad
	if _, err := Decode(Encode(args)); err == nil || strings.Contains(err.Error(), bad) {
		t.Fatalf("bad key: %v", err)
	}
}

func TestSameTunnel(t *testing.T) {
	parse := func(extra ...string) Config {
		t.Helper()
		c, err := Decode(Encode(base(extra...)))
		if err != nil {
			t.Fatal(err)
		}
		return *c
	}
	a := parse()
	if !a.SameTunnel(parse("--max-connections", "1", "--max-pending", "1", "--max-connections-per-peer", "1",
		"--setup-timeout-ms", "1", "--drain-timeout-ms", "1", "--keepalive-ms", "1000", "--require-tls", "on")) {
		t.Error("limits, timers and the TLS check need a new helper")
	}
	for _, extra := range [][]string{{"--http", "h2"}, {"--listen-port", "1"}, {"--backend", "127.0.0.2:1"}, {"--endpoint", "a:1"}} {
		if a.SameTunnel(parse(extra...)) {
			t.Errorf("%q applied to a running helper", extra)
		}
	}
}

func channelPair(t *testing.T, typ int) (int, int) {
	t.Helper()
	fds, err := unix.Socketpair(unix.AF_UNIX, typ, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Close(fds[1]) })
	return fds[0], fds[1]
}

func TestChannel(t *testing.T) {
	if _, fd := channelPair(t, unix.SOCK_DGRAM); true {
		if _, err := TakeChannel(fd); err == nil {
			t.Fatal("datagram socket accepted")
		}
	}
	w, fd := channelPair(t, unix.SOCK_SEQPACKET)
	ch, err := TakeChannel(fd)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ch.Receive(20 * time.Millisecond); err == nil || !strings.Contains(err.Error(), "no configuration") {
		t.Fatalf("silent worker: %v", err)
	}
	send := func(b []byte) {
		t.Helper()
		// As the worker does: without MSG_EOR, FreeBSD joins queued messages.
		if err := unix.Send(w, b, unix.MSG_EOR); err != nil {
			t.Fatal(err)
		}
	}
	send(Encode(base()))
	if c, err := ch.Receive(time.Second); err != nil || c.MaxConnections != 64 {
		t.Fatalf("%v %+v", err, c)
	}

	bad := make(chan error, 1)
	updates := ch.Updates(func(err error) { bad <- err })
	send([]byte("junk"))
	send(Encode(base("--max-connections", "5")))
	if c := <-updates; c.MaxConnections != 5 {
		t.Fatalf("%+v", c)
	}
	if err := <-bad; !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	unix.Close(w)
	if _, ok := <-updates; ok {
		t.Fatal("update after close")
	}
	if _, err := ch.Receive(0); err != io.EOF {
		t.Fatalf("after close: %v", err)
	}
}

func TestChannelOversized(t *testing.T) {
	w, fd := channelPair(t, unix.SOCK_SEQPACKET)
	ch, err := TakeChannel(fd)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, MaxConfigMessage+1)
	n, err := unix.SendmsgN(w, b, nil, nil, unix.MSG_DONTWAIT|unix.MSG_EOR)
	if err != nil {
		t.Fatal(err)
	}
	if n != len(b) {
		// FreeBSD sends at most net.local.seqpacket.maxseqpacket (64 KiB by
		// default) bytes as one message; the worker refuses longer settings.
		t.Skipf("the socket took %d of %d bytes", n, len(b))
	}
	if _, err := ch.Receive(time.Second); !errors.Is(err, ErrInvalid) {
		t.Fatalf("oversized: %v", err)
	}
}
