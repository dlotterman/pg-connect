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
 */

package netstack

import (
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

type netTun struct {
	ep             *channel.Endpoint
	stack          *stack.Stack
	events         chan tun.Event
	notifyHandle   *channel.NotificationHandle
	incomingPacket chan *buffer.View
	mtu            int
	hasV4, hasV6   bool

	// PGC: address bookkeeping and shutdown signalling.
	mu        sync.Mutex
	addrs     map[netip.Addr]bool
	done      chan struct{}
	closeOnce sync.Once
}

type Net netTun

func CreateNetTUN(localAddresses []netip.Addr, mtu int) (tun.Device, *Net, error) {
	opts := stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol, ipv6.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, icmp.NewProtocol6, icmp.NewProtocol4},
		HandleLocal:        true,
	}
	dev := &netTun{
		ep:             channel.New(1024, uint32(mtu), ""),
		stack:          stack.New(opts),
		events:         make(chan tun.Event, 10),
		incomingPacket: make(chan *buffer.View),
		addrs:          map[netip.Addr]bool{},
		done:           make(chan struct{}),
		mtu:            mtu,
	}
	sackEnabledOpt := tcpip.TCPSACKEnabled(true) // TCP SACK is disabled by default
	tcpipErr := dev.stack.SetTransportProtocolOption(tcp.ProtocolNumber, &sackEnabledOpt)
	if tcpipErr != nil {
		return nil, nil, fmt.Errorf("could not enable TCP SACK: %v", tcpipErr)
	}
	dev.notifyHandle = dev.ep.AddNotify(dev)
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
	var view *buffer.View
	select {
	case view = <-tun.incomingPacket:
	case <-tun.done: // PGC: was a closed-channel receive
		return 0, os.ErrClosed
	}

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

func (tun *netTun) WriteNotify() {
	pkt := tun.ep.Read()
	if pkt == nil {
		return
	}

	view := pkt.ToView()
	pkt.DecRef()

	select { // PGC: upstream sends on incomingPacket, which Close closes (panic)
	case tun.incomingPacket <- view: // Read owns the view now.
	case <-tun.done:
		view.Release()
	}
}

func (tun *netTun) Close() error {
	tun.closeOnce.Do(func() {
		close(tun.done)
		tun.stack.RemoveNIC(1)
		tun.stack.Close()
		tun.ep.RemoveNotify(tun.notifyHandle)
		tun.ep.Close()
		// PGC: upstream also closes incomingPacket, racing WriteNotify.
		// events is only written at creation, so closing it is safe.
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
