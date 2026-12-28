# Application overlays compared

[Research notes](README.md) · [Documentation](../README.md)

This page compares how much work Datum Connect and other overlay libraries
put on an application that embeds them. It asks two questions:

- Did pg-connect need its own userspace TCP/IP stack?
- What does a plain Go program need to reach other programs through each
  overlay, across NAT, with some security?

It's a desk study from December 21, 2026: connect-go at the commit the helper
pins (`a1272fbd0701`), and the other projects' public documentation. Nothing
here was measured.

## What connect-go gives an application

- `Client.Run(ctx, dev)` moves packets between the tunnel and a `Device`.
  `Device` is an alias for wireguard-go's `tun.Device`.
- The `packetio` package is the option for embedding in an application. Its
  interface is `SendPacket` and `ReceivePacket` on whole IPv6 packets.
- The connect-go README says that "a userspace network stack for embedding
  comes later". There is no `Dial` or `Listen`.
- A device's identity is its source prefix, which the provider enforces.
  Peers see an address, not a key.
- MASQUE TLS ends at the provider, so the application provides its own
  end-to-end encryption. For pg-connect that is PostgreSQL TLS.
- The provider carries IPv6 only and has no DNS. Applications dial addresses.

So connect-go is a VPN SDK: it hands over packets, not connections.

## Did pg-connect need a userspace stack?

When peers send IP packets, something must end their TCP connections. There
are three candidates:

1. **The kernel, through a TUN device.** It needs root or `CAP_NET_ADMIN`,
   which the [design goals](design-notes.md#goal) rule out.
2. **The provider.** A gateway that ends TCP and forwards byte streams, as
   with [CONNECT-TCP](https://datatracker.ietf.org/doc/draft-ietf-httpbis-connect-tcp)
   or an L4 proxy. Connect doesn't offer this. It would also make the gateway a
   proxy, so the database would no longer be an address on the gVPC.
3. **The process itself.** A userspace stack.

The pg-iroh model avoids the question by carrying streams, not IP, but every
client then needs the SDK or a forwarder. pg-connect's point is that any
workload on the gVPC reaches PostgreSQL with no extra software. That needs the
database to act as an IP host, so with Connect and without root, a userspace
stack was required.

It cost less than it looks:

- **Code.** `Device` is a `tun.Device`, so wireguard-go's gVisor netstack
  plugs in. `helper/internal/netstack` has about 440 lines that aren't tests.
- **Size.** The helper binary is about 18 MB. gVisor is a large dependency.
- **Bugs.** The stack's failure modes are the helper's. Two were found in
  [Lessons from other userspace stacks](userspace-stacks.md): a stalled tunnel
  blocked gVisor's TCP goroutines, and a SYN accept had no deadline.

Most of the work wasn't the stack. Admission by source prefix and the per-peer
loopback source addresses for `pg_hba.conf` exist because a peer's identity
is an address, which the helper carries through to PostgreSQL as an address.

## How the overlays compare

The tiers below go from most to least IP emulation.

| Tier | Examples | The application sees | Weight it carries | Who can reach it |
| --- | --- | --- | --- | --- |
| Packets, bring your own stack | connect-go, wireguard-go | IP packets | A TCP/IP stack the application adds | Any peer on the network, unmodified |
| Packets, stack bundled | Tailscale [`tsnet`](https://tailscale.com/docs/features/tsnet), NetBird [`client/embed`](https://pkg.go.dev/github.com/netbirdio/netbird/client/embed), Nebula [`service`](https://beta.pkg.go.dev/github.com/slackhq/nebula@v1.9.3/service), ZeroTier [`libzt`](https://docs.zerotier.com/sockets/) | `net.Listener` and `net.Conn`, or BSD-style sockets | The same stack, inside the library: gVisor for the three Go libraries, lwIP for libzt | Any peer on the network, unmodified |
| Streams to an identity | [iroh](https://docs.rs/iroh/), [Hyperswarm](https://npmjs.com/package/hyperdht), [OpenZiti SDK](https://pkg.go.dev/github.com/openziti/sdk-golang), libp2p | Encrypted streams to a key, topic or service name | Hole punching and relays; no IP emulation | Only peers that use the same SDK |
| Ingress only | [`ngrok-go`](https://pkg.go.dev/golang.ngrok.com/ngrok/v2) | One `net.Listener` | Small | Public clients; no mesh |
| Messaging | ZeroMQ | Message patterns over ordinary TCP | Small | Peers it can already route to; no NAT traversal, and identity only with CurveZMQ |
| Signaling | Nostr: [nostr-vpn](https://raw.githubusercontent.com/mmalmi/nostr-vpn/master/CHANGELOG.md), [NWS](https://github.com/asmogo/nws) | Depends on the project | Nostr relays handle discovery and signaling | Depends on the data path |

Notes on the tiers:

- **Bundled stacks** are the same design as pg-connect's helper. `tsnet`,
  NetBird's embed package and Nebula's `service` package each put gVisor
  behind `Listen` and `Dial`. NetBird's mesh methods work only in its
  userspace mode. libzt is licensed under BSL 1.1, which limits commercial use.
- **Stream overlays** don't emulate IP. iroh dials a public key and picks the
  protocol by ALPN, and the key is the TLS identity at both ends. OpenZiti dials
  and binds a service name, gated by service policies. Hyperswarm finds peers
  by a 32-byte topic and gives Noise-encrypted streams.
- **Nostr** solves rendezvous, not data transport. nostr-vpn uses it to
  signal and then carries traffic in userspace WireGuard, which puts it in the
  packet tier. NWS carries TCP in Nostr events, so relays limit its speed.

## The trade-off

- **Emulating IP** puts a TCP/IP stack in every client that has no kernel
  interface. In return, peers need nothing special, and identity is an
  address.
- **Streams in software** are light and give each connection a cryptographic
  identity. In return, every peer links the SDK.

connect-go sits in the packet tier without a bundled stack: Tailscale offers the
same model behind `tsnet.Listen`, while connect-go hands over the packets.

## A plain Go program on Connect today

A Go program can follow the helper:

1. Create a gVisor netstack device for the device's address.
2. Pass it to `Client.Run`.
3. Use the netstack's `DialContext` and `ListenTCP`.

The provider reports the network once a session is up. A program needs a
stable prefix, as pg-connect has from its key, or must rebuild the stack when
the prefix changes. The two gVisor fixes above apply to any such program.

## What would make Connect application-native

- A `Dial` and `Listen` API in connect-go, on a bundled userspace stack. The
  connect-go README says one is coming. The helper's `tun.go` changes are a
  possible starting point.
- Name resolution, so that applications don't dial IPv6 addresses.
- A way to map a source prefix to the device or identity behind it, so that
  applications can authorize by identity, not by address.
- Optionally, a stream mode such as CONNECT-TCP for clients that only dial
  out and don't need an address.

## Sources

- connect-go: `doc.go`, `driver.go`, `packetio/packetio.go` and `README.md` at
  the pinned commit.
- [tsnet](https://tailscale.com/docs/features/tsnet) and its
  [package reference](https://pkg.go.dev/tailscale.com/tsnet@v1.106.4).
- [NetBird `client/embed`](https://pkg.go.dev/github.com/netbirdio/netbird/client/embed).
- [Nebula `service`](https://beta.pkg.go.dev/github.com/slackhq/nebula@v1.9.3/service),
  at v1.9.3, which isn't the latest release.
- [ZeroTier Sockets (libzt)](https://docs.zerotier.com/sockets/).
- [iroh](https://docs.rs/iroh/).
- [OpenZiti Go SDK](https://pkg.go.dev/github.com/openziti/sdk-golang) and
  [Go is amazing for zero trust](https://blog.openziti.io/go-is-amazing-for-zero-trust).
- [HyperDHT](https://npmjs.com/package/hyperdht) and
  [P2P from scratch](https://pears.com/news/p2p-from-scratch-part-1-the-internet-is-hostile/).
- [ngrok-go v2](https://pkg.go.dev/golang.ngrok.com/ngrok/v2).
- [nostr-vpn changelog](https://raw.githubusercontent.com/mmalmi/nostr-vpn/master/CHANGELOG.md)
  and [NWS](https://github.com/asmogo/nws). The nostr-vpn details come from its
  changelog and secondary coverage; its source wasn't read.
- [CONNECT-TCP](https://datatracker.ietf.org/doc/draft-ietf-httpbis-connect-tcp)
  and [CONNECT-UDP listen](https://datatracker.ietf.org/doc/draft-ietf-masque-connect-udp-listen/).
