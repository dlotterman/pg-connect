//go:build harness

package main

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"

	"pg-connect/helper/internal/status"
)

// supMain is a stand-in for the pg_connect worker, TEST-ONLY. It runs
//
//	pgc-harness sup -- <helper> pgc-supervised-v1 ... --status-fd 3
//
// with the child end of a SOCK_DGRAM socketpair as fd 3, decodes every
// datagram, checks it against the supervisor validation rules of
// docs/helper-contract.md section 2, forwards SIGHUP/SIGTERM/SIGUSR1 to the
// child, and prints one "SUP ..." line per event on stdout:
//
//	SUP S | SUP R | SUP PKT key=value ... | SUP INVALID reason | SUP EXIT code=N
func supMain(args []string) int {
	cmdline := args
	for i, a := range args {
		if a == "--" {
			cmdline = args[i+1:]
			break
		}
	}
	if len(cmdline) == 0 {
		fmt.Fprintln(os.Stderr, "usage: pgc-harness sup -- helper args...")
		return 2
	}
	maxOpen := uint64(64)
	for i, a := range cmdline {
		if a == "--max-connections" && i+1 < len(cmdline) {
			if n, err := strconv.ParseUint(cmdline[i+1], 10, 64); err == nil {
				maxOpen = n
			}
		}
	}
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	rd, wr := fds[0], fds[1]
	child := os.NewFile(uintptr(wr), "status")
	cmd := exec.Command(cmdline[0], cmdline[1:]...)
	cmd.Stdin = nil // /dev/null
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	cmd.ExtraFiles = []*os.File{child} // becomes fd 3
	sigs := make(chan os.Signal, 8)
	signal.Notify(sigs, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGUSR1)
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "start:", err)
		return 1
	}
	child.Close()
	fmt.Printf("SUP started pid=%d\n", cmd.Process.Pid)

	go func() {
		for s := range sigs {
			_ = cmd.Process.Signal(s)
		}
	}()
	waited := make(chan int, 1)
	go func() {
		err := cmd.Wait()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode() // -1 if killed by a signal
		}
		waited <- code
	}()

	v := &validator{maxOpen: maxOpen}
	buf := make([]byte, 1024)
	_ = unix.SetsockoptTimeval(rd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Usec: 100_000})
	for {
		n, _, err := unix.Recvfrom(rd, buf, 0)
		if err == nil {
			v.datagram(buf[:n])
		}
		select {
		case code := <-waited:
			// Drain whatever the child sent before it exited.
			for {
				n, _, err := unix.Recvfrom(rd, buf, unix.MSG_DONTWAIT)
				if err != nil {
					break
				}
				v.datagram(buf[:n])
			}
			fmt.Printf("SUP EXIT code=%d\n", code)
			return 0
		default:
		}
	}
}

type validator struct {
	maxOpen uint64
	started bool
	ready   bool
	lastSeq uint64
	lastMS  uint64
	packets int
}

func (v *validator) bad(format string, a ...any) {
	fmt.Printf("SUP INVALID "+format+"\n", a...)
}

func (v *validator) datagram(p []byte) {
	switch {
	case len(p) == 1 && p[0] == 'S':
		if v.started {
			v.bad("second S")
		}
		v.started = true
		fmt.Println("SUP S")
	case len(p) == 1 && p[0] == 'R':
		if !v.started {
			v.bad("R before S")
		}
		if v.ready {
			v.bad("second R")
		}
		v.ready = true
		fmt.Println("SUP R")
	case len(p) == status.PacketLen:
		v.stats(p)
	default:
		v.bad("datagram of %d bytes", len(p))
	}
}

var (
	stateNames     = []string{"connecting", "up", "fallback", "down", "revoked"}
	transportNames = []string{"none", "h3", "h2"}
)

func (v *validator) stats(p []byte) {
	s, err := status.Decode(p)
	if err != nil {
		v.bad("%v", err)
		return
	}
	if !v.started {
		v.bad("stats before S")
	}
	now := status.MonotonicMS()
	if s.Seq <= v.lastSeq {
		v.bad("sequence %d not greater than %d", s.Seq, v.lastSeq)
	}
	if s.MonotonicMS < v.lastMS {
		v.bad("time went backwards")
	}
	if s.MonotonicMS > now {
		v.bad("time in the future")
	}
	if now-s.MonotonicMS > 3000 {
		v.bad("older than 3 s (%d ms)", now-s.MonotonicMS)
	}
	if s.State > 4 || s.Transport > 2 {
		v.bad("state %d transport %d out of range", s.State, s.Transport)
	} else if (s.Transport == 0) != (s.State == 0 || s.State == 3 || s.State == 4) {
		v.bad("transport %d inconsistent with state %d", s.Transport, s.State)
	}
	if s.Bound > 1 || (s.Bound == 0 && (s.AddrHigh != 0 || s.AddrLow != 0)) {
		v.bad("bound %d with address %x/%x", s.Bound, s.AddrHigh, s.AddrLow)
	}
	if s.SessionsOpen > v.maxOpen {
		v.bad("open %d > max_connections %d", s.SessionsOpen, v.maxOpen)
	}
	if s.Words()[27] != 0 {
		v.bad("word 27 is %d", s.Words()[27])
	}
	v.lastSeq, v.lastMS = s.Seq, s.MonotonicMS
	v.packets++
	st, tr := "?", "?"
	if s.State < 5 {
		st = stateNames[s.State]
	}
	if s.Transport < 3 {
		tr = transportNames[s.Transport]
	}
	addr := "-"
	if a := s.Addr(); a.IsValid() {
		addr = a.String()
	}
	fmt.Printf("SUP PKT seq=%d state=%s transport=%s reconnects=%d pkts_in=%d pkts_out=%d bytes_in=%d bytes_out=%d dropped=%d "+
		"bound=%d addr=%s open=%d accepted=%d refused_policy=%d refused_global=%d refused_peer=%d refused_pending=%d "+
		"dial_fail=%d to_backend=%d to_peer=%d closed_reload=%d closed_addr=%d policy_gen=%d rules=%d setup_ms=%d\n",
		s.Seq, st, tr, s.Reconnects, s.TunnelPktsIn, s.TunnelPktsOut, s.TunnelBytesIn, s.TunnelBytesOut, s.TunnelPktsDropped,
		s.Bound, addr, s.SessionsOpen, s.SessionsAccepted, s.RefusedNoPolicy, s.RefusedGlobal, s.RefusedPerPeer, s.RefusedPending,
		s.BackendDialFailures, s.BytesToBackend, s.BytesToPeer, s.ClosedByReload, s.ClosedByAddrChange, s.PolicyGeneration, s.PolicyRules, s.SetupLatencyMS)
}
