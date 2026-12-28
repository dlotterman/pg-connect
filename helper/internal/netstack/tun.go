/* SPDX-License-Identifier: MIT
 *
 * Copyright (C) 2017-2025 WireGuard LLC. All Rights Reserved.
 *
 * FORKED for pg-connect from golang.zx2c4.com/wireguard
 * tun/netstack/tun.go (the commit connect-go pins). Changes, all marked
 * "PGC:":
 *   - DNS resolver, ICMP ping, UDP and the gonet dial/listen helpers removed.
 *   - SetAddresses adds/removes NIC addresses after creation.
 *   - SYN-time admission via tcp.Forwarder (forwarder.go); test-only dialing in
 *     dial_harness.go (build tag "harness").
 *   - Close() no longer sends on a closed channel; Read/Write return
 *     os.ErrClosed after Close.
 *   - Done() channel so a supervisor can see the stack die.
 *   - The link pulls outbound packets (Read and ReadContext wait on the
 *     endpoint's queue) instead of WriteNotify pushing each one into an
 *     unbuffered channel. WriteNotify runs on gVisor's shared TCP goroutines,
 *     so a tunnel that stopped reading froze every connection's timers.
 *     A full queue now drops the packet, and TCP sends it again.
 */

package netstack

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"sync"
	"syscall"

	"golang.zx2c4.com/wireguard/tun"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/icmp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
)

// PGC: queueLength bounds the outbound packets waiting for the tunnel. It
// was 1024, about 1.3 MB in front of a short query when the tunnel is slow.
const queueLength = 256

// BufferSize (PGC) is the largest TCP send or receive buffer of a session in
// the userspace stack. 1 MiB fills about 80 Mbit/s at 100 ms round trip.
const BufferSize = 1 << 20

type netTun struct {
	ep           *channel.Endpoint
	stack        *stack.Stack
	events       chan tun.Event
	mtu          int
	hasV4, hasV6 bool

	// PGC: address bookkeeping and shutdown signalling.
	mu        sync.Mutex
	addrs     map[netip.Addr]bool
	done      chan struct{}
	closeOnce sync.Once
}

type Net netTun

// tcpProtocol makes each stack's TCP. Tests replace it to install a probe.
var tcpProtocol stack.TransportProtocolFactory = tcp.NewProtocol

func CreateNetTUN(localAddresses []netip.Addr, mtu int) (tun.Device, *Net, error) {
	opts := stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol, ipv6.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcpProtocol, icmp.NewProtocol6, icmp.NewProtocol4},
		HandleLocal:        true,
	}
	dev := &netTun{
		ep:     channel.New(queueLength, uint32(mtu), ""),
		stack:  stack.New(opts),
		events: make(chan tun.Event, 10),
		addrs:  map[netip.Addr]bool{},
		done:   make(chan struct{}),
		mtu:    mtu,
	}
	sackEnabledOpt := tcpip.TCPSACKEnabled(true) // PGC: already the default; kept to fail loudly if that changes
	tcpipErr := dev.stack.SetTransportProtocolOption(tcp.ProtocolNumber, &sackEnabledOpt)
	if tcpipErr != nil {
		return nil, nil, fmt.Errorf("could not enable TCP SACK: %v", tcpipErr)
	}
	// PGC: turn off RACK loss detection and its tail loss probes. After a
	// retransmission timeout, gVisor's RACK finds loss in the same flight,
	// enters SACK recovery and then resends about two segments per timeout,
	// so a 300 ms outage in a bulk transfer outlasted the session's 20 s user
	// timeout (TestOutageRecovery). Without RACK, the duplicate-ACK path waits
	// for the timeout's recovery point and resends the window in slow start.
	recovery := tcpip.TCPRecovery(0)
	if err := dev.stack.SetTransportProtocolOption(tcp.ProtocolNumber, &recovery); err != nil {
		return nil, nil, fmt.Errorf("TCP loss recovery: %v", err)
	}
	// PGC: fix each session's buffers at BufferSize each way, so that the
	// helper's memory is bounded by its session limit (sandbox.MemoryLimit).
	// gVisor would otherwise let a send buffer grow to 4 MiB.
	sndRange := tcpip.TCPSendBufferSizeRangeOption{Min: 4096, Default: BufferSize, Max: BufferSize}
	rcvRange := tcpip.TCPReceiveBufferSizeRangeOption{Min: 4096, Default: BufferSize, Max: BufferSize}
	if err := dev.stack.SetTransportProtocolOption(tcp.ProtocolNumber, &sndRange); err != nil {
		return nil, nil, fmt.Errorf("TCP send buffer range: %v", err)
	}
	if err := dev.stack.SetTransportProtocolOption(tcp.ProtocolNumber, &rcvRange); err != nil {
		return nil, nil, fmt.Errorf("TCP receive buffer range: %v", err)
	}
	tcpipErr = dev.stack.CreateNIC(1, dev.ep)
	if tcpipErr != nil {
		return nil, nil, fmt.Errorf("CreateNIC: %v", tcpipErr)
	}
	for _, ip := range localAddresses {
		if err := dev.addAddr(ip); err != nil {
			return nil, nil, err
		}
	}

	dev.events <- tun.EventUp
	return dev, (*Net)(dev), nil
}

// PGC: addAddr installs a default route for the first address of each
// family. gVisor keeps the route even when that address is removed.
func (tun *netTun) addAddr(ip netip.Addr) error {
	var protoNumber tcpip.NetworkProtocolNumber
	if ip.Is4() {
		protoNumber = ipv4.ProtocolNumber
	} else if ip.Is6() {
		protoNumber = ipv6.ProtocolNumber
	}
	protoAddr := tcpip.ProtocolAddress{
		Protocol:          protoNumber,
		AddressWithPrefix: tcpip.AddrFromSlice(ip.AsSlice()).WithPrefix(),
	}
	if err := tun.stack.AddProtocolAddress(1, protoAddr, stack.AddressProperties{}); err != nil {
		return fmt.Errorf("AddProtocolAddress(%v): %v", ip, err)
	}
	tun.addrs[ip] = true
	if ip.Is4() && !tun.hasV4 {
		tun.hasV4 = true
		tun.stack.AddRoute(tcpip.Route{Destination: header.IPv4EmptySubnet, NIC: 1})
	} else if ip.Is6() && !tun.hasV6 {
		tun.hasV6 = true
		tun.stack.AddRoute(tcpip.Route{Destination: header.IPv6EmptySubnet, NIC: 1})
	}
	return nil
}

// SetAddresses (PGC) makes want the NIC's complete address set, adding the
// missing and removing the extra ones. It is safe to call with the current
// set (no-op). The splice manager closes sessions on the old address
// before calling this method.
func (n *Net) SetAddresses(want []netip.Addr) error {
	tun := (*netTun)(n)
	tun.mu.Lock()
	defer tun.mu.Unlock()
	select {
	case <-tun.done:
		return os.ErrClosed
	default:
	}
	wantSet := map[netip.Addr]bool{}
	for _, a := range want {
		wantSet[a] = true
	}
	for a := range tun.addrs {
		if !wantSet[a] {
			if err := tun.stack.RemoveAddress(1, tcpip.AddrFromSlice(a.AsSlice())); err != nil {
				return fmt.Errorf("RemoveAddress(%v): %v", a, err)
			}
			delete(tun.addrs, a)
		}
	}
	for _, a := range want {
		if !tun.addrs[a] {
			if err := tun.addAddr(a); err != nil {
				return err
			}
		}
	}
	return nil
}

// Done (PGC) is closed when the device is closed, from Close or by the
// owner. A supervisor can select on it to notice its stack dying.
func (n *Net) Done() <-chan struct{} { return (*netTun)(n).done }

// Close (PGC) closes the device the way connect-go's owner would.
func (n *Net) Close() error { return (*netTun)(n).Close() }

func (tun *netTun) Name() (string, error) {
	return "go", nil
}

func (tun *netTun) File() *os.File {
	return nil
}

func (tun *netTun) Events() <-chan tun.Event {
	return tun.events
}

func (tun *netTun) Read(buf [][]byte, sizes []int, offset int) (int, error) {
	return tun.ReadContext(context.Background(), buf, sizes, offset)
}

// ReadContext (PGC) is Read, but returns ctx's error, without taking a
// packet, once ctx ends. connect-go uses it to stop reading between runs, so
// a reconnect no longer drops the first packet the stack sends. Close ends
// it too: closing the endpoint closes its queue.
//
// gVisor's queue selects between a packet and ctx, and Go picks at random
// when both are ready, so check ctx first: a read whose ctx has already ended
// must not take a packet meant for the next run. A cancel that lands while the
// read waits can still race a packet arriving at the same moment; that packet
// is lost on the old run, and TCP sends it again.
func (tun *netTun) ReadContext(ctx context.Context, buf [][]byte, sizes []int, offset int) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	pkt := tun.ep.ReadContext(ctx)
	if pkt == nil {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		return 0, os.ErrClosed
	}
	view := pkt.ToView()
	pkt.DecRef()
	n, err := view.Read(buf[0][offset:])
	view.Release() // PGC: Read copies the bytes. Return the view to its pool.
	if err != nil {
		return 0, err
	}
	sizes[0] = n
	return 1, nil
}

func (tun *netTun) Write(buf [][]byte, offset int) (int, error) {
	select { // PGC
	case <-tun.done:
		return 0, os.ErrClosed
	default:
	}
	for _, buf := range buf {
		packet := buf[offset:]
		if len(packet) == 0 {
			continue
		}

		var protocol tcpip.NetworkProtocolNumber
		switch packet[0] >> 4 {
		case 4:
			protocol = header.IPv4ProtocolNumber
		case 6:
			protocol = header.IPv6ProtocolNumber
		default:
			return 0, syscall.EAFNOSUPPORT
		}
		// PGC: InjectInbound borrows our reference for the duration of the call.
		pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(packet)})
		tun.ep.InjectInbound(protocol, pkt)
		pkt.DecRef()
	}
	return len(buf), nil
}

func (tun *netTun) Close() error {
	tun.closeOnce.Do(func() {
		close(tun.done)
		tun.stack.RemoveNIC(1)
		tun.stack.Close()
		tun.ep.Close() // PGC: also ends a waiting Read or ReadContext
		// PGC: events is only written at creation, so closing it is safe.
		if tun.events != nil {
			close(tun.events)
		}
	})
	return nil
}

func (tun *netTun) MTU() (int, error) {
	return tun.mtu, nil
}

func (tun *netTun) BatchSize() int {
	return 1
}
