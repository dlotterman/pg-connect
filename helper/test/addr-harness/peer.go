//go:build harness

package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"reflect"
	"time"
	"unsafe"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/waiter"

	"pg-connect/helper/internal/netstack"
)

// stackOf digs the gVisor stack out of the (unexported) field of the peer
// netstack, so a connection can be dialed with TCP keepalive / user timeout set
// on the endpoint before the handshake. TEST-ONLY; the production code is not touched.
func stackOf(n *netstack.Net) *stack.Stack {
	f := reflect.ValueOf(n).Elem().FieldByName("stack")
	return reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem().Interface().(*stack.Stack)
}

// peerDial is DialTCPWithBind plus the peer options: it models the remote client's
// kernel TCP (libpq keepalives_idle/interval/count and tcp_user_timeout).
func (h *harness) peerDial(ctx context.Context, laddr, raddr netip.AddrPort) (net.Conn, error) {
	s := stackOf(h.peer)
	var wq waiter.Queue
	ep, terr := s.NewEndpoint(tcp.ProtocolNumber, ipv6.ProtocolNumber, &wq)
	if terr != nil {
		return nil, errors.New(terr.String())
	}
	if idle := h.kaIdle.Load(); idle > 0 {
		ep.SocketOptions().SetKeepAlive(true)
		i := tcpip.KeepaliveIdleOption(time.Duration(idle) * time.Second)
		_ = ep.SetSockOpt(&i)
		iv := tcpip.KeepaliveIntervalOption(time.Duration(h.kaIntvl.Load()) * time.Second)
		_ = ep.SetSockOpt(&iv)
		_ = ep.SetSockOptInt(tcpip.KeepaliveCountOption, int(h.kaCount.Load()))
	}
	if u := h.uto.Load(); u > 0 {
		o := tcpip.TCPUserTimeoutOption(time.Duration(u) * time.Millisecond)
		_ = ep.SetSockOpt(&o)
	}
	we, ch := waiter.NewChannelEntry(waiter.WritableEvents)
	wq.EventRegister(&we)
	defer wq.EventUnregister(&we)
	full := func(a netip.AddrPort) tcpip.FullAddress {
		return tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFromSlice(a.Addr().AsSlice()), Port: a.Port()}
	}
	if err := ep.Bind(full(laddr)); err != nil {
		ep.Close()
		return nil, fmt.Errorf("bind: %s", err)
	}
	err := ep.Connect(full(raddr))
	if _, ok := err.(*tcpip.ErrConnectStarted); ok {
		select {
		case <-ctx.Done():
			ep.Close()
			return nil, ctx.Err()
		case <-ch:
		}
		err = ep.LastError()
	}
	if err != nil {
		ep.Close()
		return nil, errors.New(err.String())
	}
	return gonet.NewTCPConn(&wq, ep), nil
}
