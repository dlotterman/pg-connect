// Package status publishes the helper's state to the supervisor on fd 3:
// a 1-byte 'S' after validation, a 1-byte 'R' when the listener is first
// bound, and a 296-byte PGCS0002 snapshot every second
// (docs/helper-contract.md section 2). Sends are non-blocking datagrams.
package status

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const (
	Header    = "PGCS0002"
	NumWords  = 36
	PacketLen = 8 + NumWords*8 // 296
)

// State is word 2, Transport word 3.
const (
	StateConnecting = 0
	StateUp         = 1
	StateFallback   = 2
	StateDown       = 3
	StateRevoked    = 4

	TransportNone = 0
	TransportH3   = 1
	TransportH2   = 2
)

// Snapshot holds the 36 words by name. Words 27 and 35 are reserved and always 0.
type Snapshot struct {
	Seq                 uint64 // 0
	MonotonicMS         uint64 // 1
	State               uint64 // 2
	Transport           uint64 // 3
	Reconnects          uint64 // 4
	TunnelPktsIn        uint64 // 5
	TunnelPktsOut       uint64 // 6
	TunnelBytesIn       uint64 // 7
	TunnelBytesOut      uint64 // 8
	TunnelPktsDropped   uint64 // 9
	Bound               uint64 // 10
	AddrHigh, AddrLow   uint64 // 11, 12: big-endian halves of the IPv6 address
	SessionsOpen        uint64 // 13
	SessionsAccepted    uint64 // 14
	RefusedNoPolicy     uint64 // 15
	RefusedGlobal       uint64 // 16
	RefusedPerPeer      uint64 // 17
	RefusedPending      uint64 // 18
	BackendDialFailures uint64 // 19
	BytesToBackend      uint64 // 20
	BytesToPeer         uint64 // 21
	ClosedByReload      uint64 // 22
	ClosedByAddrChange  uint64 // 23
	PolicyGeneration    uint64 // 24
	PolicyRules         uint64 // 25
	SetupLatencyMS      uint64 // 26
	// The helper's own footprint and confinement (sandbox.Usage).
	MemoryBytes      uint64 // 28: resident set size
	MemoryLimitBytes uint64 // 29: the Go runtime's memory limit
	OpenFiles        uint64 // 30
	OpenFilesLimit   uint64 // 31: RLIMIT_NOFILE
	Goroutines       uint64 // 32
	Threads          uint64 // 33
	Sandbox          uint64 // 34: sandbox.Report.Word
}

// Names lists the word names in wire order (word 27 is "reserved").
var Names = [NumWords]string{
	"sequence", "monotonic_ms", "state", "transport", "reconnects",
	"tunnel_packets_in", "tunnel_packets_out", "tunnel_bytes_in", "tunnel_bytes_out", "tunnel_packets_dropped",
	"listener_bound", "address_high", "address_low", "sessions_open", "sessions_accepted",
	"refused_no_policy", "refused_global", "refused_per_peer", "refused_pending", "backend_dial_failures",
	"bytes_peer_to_backend", "bytes_backend_to_peer", "closed_by_reload", "closed_by_address_change",
	"policy_generation", "policy_rules", "tunnel_setup_latency_ms", "reserved",
	"memory_bytes", "memory_limit_bytes", "open_files", "open_files_limit", "goroutines", "threads",
	"sandbox", "reserved2",
}

// Words returns the snapshot in wire order.
func (s Snapshot) Words() [NumWords]uint64 {
	return [NumWords]uint64{
		s.Seq, s.MonotonicMS, s.State, s.Transport, s.Reconnects,
		s.TunnelPktsIn, s.TunnelPktsOut, s.TunnelBytesIn, s.TunnelBytesOut, s.TunnelPktsDropped,
		s.Bound, s.AddrHigh, s.AddrLow, s.SessionsOpen, s.SessionsAccepted,
		s.RefusedNoPolicy, s.RefusedGlobal, s.RefusedPerPeer, s.RefusedPending, s.BackendDialFailures,
		s.BytesToBackend, s.BytesToPeer, s.ClosedByReload, s.ClosedByAddrChange,
		s.PolicyGeneration, s.PolicyRules, s.SetupLatencyMS, 0,
		s.MemoryBytes, s.MemoryLimitBytes, s.OpenFiles, s.OpenFilesLimit, s.Goroutines, s.Threads,
		s.Sandbox, 0,
	}
}

// SetAddr stores an IPv6 address as two big-endian halves: word 11 holds
// bytes 0..7 and word 12 bytes 8..15 of the address as network-order
// integers. The invalid address clears both.
func (s *Snapshot) SetAddr(a netip.Addr) {
	s.AddrHigh, s.AddrLow = 0, 0
	if a.Is6() && !a.Is4In6() {
		b := a.As16()
		s.AddrHigh = binary.BigEndian.Uint64(b[:8])
		s.AddrLow = binary.BigEndian.Uint64(b[8:])
	}
}

// Addr is the inverse of SetAddr; invalid when both words are 0.
func (s *Snapshot) Addr() netip.Addr {
	if s.AddrHigh == 0 && s.AddrLow == 0 {
		return netip.Addr{}
	}
	var b [16]byte
	binary.BigEndian.PutUint64(b[:8], s.AddrHigh)
	binary.BigEndian.PutUint64(b[8:], s.AddrLow)
	return netip.AddrFrom16(b)
}

// Encode is the wire format: the header, then 36 little-endian u64 words.
func Encode(s *Snapshot) [PacketLen]byte {
	var p [PacketLen]byte
	copy(p[:8], Header)
	for i, w := range s.Words() {
		binary.LittleEndian.PutUint64(p[8+i*8:], w)
	}
	return p
}

// Decode parses a packet, as the supervisor does: byte by byte, no casts.
func Decode(p []byte) (Snapshot, error) {
	if len(p) != PacketLen || string(p[:8]) != Header {
		return Snapshot{}, fmt.Errorf("status: not a %s packet (%d bytes)", Header, len(p))
	}
	var w [NumWords]uint64
	for i := range w {
		w[i] = binary.LittleEndian.Uint64(p[8+i*8:])
	}
	return Snapshot{
		Seq: w[0], MonotonicMS: w[1], State: w[2], Transport: w[3], Reconnects: w[4],
		TunnelPktsIn: w[5], TunnelPktsOut: w[6], TunnelBytesIn: w[7], TunnelBytesOut: w[8], TunnelPktsDropped: w[9],
		Bound: w[10], AddrHigh: w[11], AddrLow: w[12], SessionsOpen: w[13], SessionsAccepted: w[14],
		RefusedNoPolicy: w[15], RefusedGlobal: w[16], RefusedPerPeer: w[17], RefusedPending: w[18], BackendDialFailures: w[19],
		BytesToBackend: w[20], BytesToPeer: w[21], ClosedByReload: w[22], ClosedByAddrChange: w[23],
		PolicyGeneration: w[24], PolicyRules: w[25], SetupLatencyMS: w[26],
		MemoryBytes: w[28], MemoryLimitBytes: w[29], OpenFiles: w[30], OpenFilesLimit: w[31],
		Goroutines: w[32], Threads: w[33], Sandbox: w[34],
	}, nil
}

// Channel is the supervisor's end of fd 3. A nil *Channel is valid and
// discards everything (standalone mode).
type Channel struct{ fd int }

// Take validates the inherited descriptor (it must be a SOCK_DGRAM socket)
// and sets FD_CLOEXEC on it. The channel owns the descriptor afterwards.
func Take(fd int) (*Channel, error) {
	typ, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_TYPE)
	if err != nil {
		return nil, fmt.Errorf("status fd %d is not a socket: %w", fd, err)
	}
	if typ != unix.SOCK_DGRAM {
		return nil, fmt.Errorf("status fd %d is not a SOCK_DGRAM socket", fd)
	}
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_SETFD, unix.FD_CLOEXEC); err != nil {
		return nil, fmt.Errorf("status fd %d: FD_CLOEXEC: %w", fd, err)
	}
	return &Channel{fd: fd}, nil
}

// send never blocks (MSG_DONTWAIT is per call, so even a descriptor that was
// left blocking cannot stall the helper) and never raises SIGPIPE. A full
// socket buffer or a closed supervisor drops the datagram.
func (c *Channel) send(p []byte) error {
	if c == nil {
		return nil
	}
	for {
		err := unix.Send(c.fd, p, unix.MSG_DONTWAIT|unix.MSG_NOSIGNAL)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err
	}
}

// Started sends the 'S' event: configuration validated, tunnel not started.
func (c *Channel) Started() { _ = c.send([]byte{'S'}) }

// Ready sends the 'R' event: the listener is bound on an assigned address.
func (c *Channel) Ready() { _ = c.send([]byte{'R'}) }

// Stats sends one snapshot.
func (c *Channel) Stats(s *Snapshot) error {
	p := Encode(s)
	return c.send(p[:])
}

// MonotonicMS is CLOCK_MONOTONIC in milliseconds, the clock the supervisor
// compares against.
func MonotonicMS() uint64 {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		return 0
	}
	return uint64(ts.Sec)*1000 + uint64(ts.Nsec)/1_000_000
}

// Publisher sends a snapshot every interval. sample fills in everything but
// the sequence and the clock.
type Publisher struct {
	mu     sync.Mutex
	ch     *Channel
	sample func() Snapshot
	seq    uint64
}

func NewPublisher(ch *Channel, sample func() Snapshot) *Publisher {
	return &Publisher{ch: ch, sample: sample}
}

// Publish sends one snapshot now with the next sequence number. Each send
// consumes a number, so dropped datagrams leave gaps in the sequence.
func (p *Publisher) Publish() {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.sample()
	p.seq++
	s.Seq = p.seq
	s.MonotonicMS = MonotonicMS()
	_ = p.ch.Stats(&s)
}

// Run publishes immediately and then every interval until stop is closed.
func (p *Publisher) Run(interval time.Duration, stop <-chan struct{}) {
	t := time.NewTicker(interval)
	defer t.Stop()
	p.Publish()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			p.Publish()
		}
	}
}
