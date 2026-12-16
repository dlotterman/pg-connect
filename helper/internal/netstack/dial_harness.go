//go:build harness

package netstack

import (
	"context"
	"net/netip"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
)

// TEST-ONLY (build tag harness): the harness's "peer" netstack dials the
// helper from chosen source addresses. Not part of the production binary.

func convertToFullAddr(endpoint netip.AddrPort) (tcpip.FullAddress, tcpip.NetworkProtocolNumber) {
	pn := tcpip.NetworkProtocolNumber(ipv6.ProtocolNumber)
	if endpoint.Addr().Is4() {
		pn = ipv4.ProtocolNumber
	}
	return tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFromSlice(endpoint.Addr().AsSlice()), Port: endpoint.Port()}, pn
}

// DialContextTCPFrom dials raddr with laddr as the source address.
func (n *Net) DialContextTCPFrom(ctx context.Context, laddr, raddr netip.AddrPort) (*gonet.TCPConn, error) {
	lfa, _ := convertToFullAddr(laddr)
	rfa, pn := convertToFullAddr(raddr)
	return gonet.DialTCPWithBind(ctx, n.stack, lfa, rfa, pn)
}
