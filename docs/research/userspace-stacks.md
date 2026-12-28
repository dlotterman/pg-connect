# Lessons from other userspace TCP/IP stacks

[Research notes](README.md) · [Documentation](../README.md)

This page records what pg-connect can learn from other userspace network
stacks, and what it shouldn't copy. We compared the helper at `9541bcf` with
these sources:

| Project | Commit read | Kind |
| --- | --- | --- |
| [passt](https://passt.top/passt/) (second pass) | `61af983` | Translates a guest's network to host sockets |
| [google/netstack](https://github.com/google/netstack) | `55fcc16` (archived) | Predecessor of gVisor `pkg/tcpip` |
| gVisor `pkg/tcpip`, as pinned | `39ed1f5ac29c` | The stack the helper uses |
| tailscale `wgengine/netstack` | `c3c5be1` | Production user of gVisor `pkg/tcpip` |
| containers/gvisor-tap-vsock | `c86ea26` | Production user of gVisor `pkg/tcpip` |
| [jserv/nstack](https://github.com/jserv/nstack) | `3ff7a47` | Teaching stack, separate stack process |
| [frebib/netstack](https://github.com/frebib/netstack) | `600fb6f` | Teaching stack, RFC 793 as written |
| [LKL](https://github.com/lkl/linux) ([Library OS / NUSE](https://libos-nuse.github.io/)) | `642b93a` | The Linux kernel stack as a library |
| [Seastar](https://github.com/scylladb/seastar) | `683e35c` | Shared-nothing, kernel-bypass stack |
| [mTCP](https://github.com/mtcp-stack/mtcp) | `0463aad` | Per-core, kernel-bypass stack |

The first passt pass already led to
returned packet buffers, one shutdown deadline, and checked half-closes. This
page doesn't repeat them.

All experiments ran on a scratch copy of `helper/` with the in-memory pair of
gVisor stacks. None ran against Datum Connect.

**Status.** Lessons 1 and 2 are built, and lesson 6 is built in part: the stall
probe from lesson 1 is now a test (`helper/internal/netstack/stall_test.go`).
The slow-reader runs are not tests yet. RACK is off since December 28, 2026, for
the reasons in [Why bulk transfers stalled](gvisor-stall.md). The other lessons
are proposals.

## Summary

No project gives a reason to replace gVisor. The lessons are about four things:
not blocking the stack on the tunnel, bounding every phase of a connection,
seeing what the stack does, and testing the edges that matter for security.

| # | Lesson | Source | Verdict |
| --- | --- | --- | --- |
| 1 | Pull outbound packets; never block the stack on the tunnel | Seastar, tailscale | Adopt |
| 2 | Bound the handshake after the backend dial | passt | Adopt |
| 3 | Export gVisor's TCP counters | tailscale, LKL, frebib | Adopt |
| 4 | Log TCP info for each session when it closes | LKL (`ss`), frebib | Adopt |
| 5 | Scripted packet tests for admission and RST | gVisor packetdrill, LKL | Adopt |
| 6 | Regression tests for slow readers and stalled tunnels | passt, Seastar | Adopt |
| 7 | Loss recovery: RACK off, CUBIC | tailscale, gVisor issues | RACK off: adopted. CUBIC: not tried |
| 8 | Cap per-connection buffers | Seastar, mTCP, tailscale | Try, measure first |
| 9 | `PR_SET_NO_NEW_PRIVS`, then Landlock | passt | Adopt, then try |
| 10 | Optional header-only packet capture | frebib | Adopt, off by default |
| 11 | Pass resets on as resets | passt | Try |
| 12 | Cap `GOMAXPROCS`; measure memory per idle session | Seastar, passt | Try |

## 1. Don't block the stack on the tunnel

`WriteNotify` in `helper/internal/netstack/tun.go` takes one packet from the
`channel.Endpoint` queue. It then waits on an unbuffered channel until
connect-go's pump calls `Read`. gVisor calls `WriteNotify` from the sending
goroutine. That includes its shared TCP processor goroutines (one per
`GOMAXPROCS`), which may hold an endpoint lock. The 1024-packet queue therefore
never fills.

connect-go's pump stops reading while it reconnects once its own 64-packet
queue is full. Then the whole stack waits on it.

- **Measured:** a probe stopped reading the server device for 20 s. Keepalive
  didn't end an idle connection, the user timeout didn't end a busy one, and
  `Conn.Abort` didn't return.
- **Fix:** Seastar's model, which tailscale also uses. The link pulls packets
  and the stack never pushes. `Read` calls `ep.ReadContext` with a context
  that `Close` cancels, and `WriteNotify` goes away. A full queue then drops a
  packet, and TCP sends it again. Add `ReadContext` to the device, which
  connect-go's pump uses to interrupt a read.
- **Measured with the fix:** `Abort` returned in 0.2 s, the idle connection
  ended at 3.7 s and the busy one at 4.0 s. In `BenchmarkTCPStream`, CPU time
  per 8 MiB fell from about 130 ms to 90 ms. Both stacks ran the change.
- **Also:** shrink the queue to 128–256 packets. A full 1024-packet queue is
  about 1.3 MB in front of a short query.

**Built.** The device pulls from a 256-packet queue through `ReadContext`.
`TestStalledTunnelKeepsTimers` stops reading the server device during a
transfer: `Abort` must return within 2 s, and the idle and busy connections
must end within 8 s. On the old device all three fail. With the change, the
busy connection ended at about 4.0 s and the idle one at about 5.0 s.

gVisor's `ReadContext` picks at random between a queued packet and an ended
context, so the device checks the context first. Without that check, reads
with an already canceled context took 49 of 100 queued packets in a review
run; `TestCanceledReadLeavesPackets` covers it.

Batching (`BatchSize` > 1) is cheap after this change. It is a throughput
gain, so measure it before adopting it.

## 2. Bound the handshake

`Manager.HandleSYN` in `helper/internal/splice/manager.go` dials PostgreSQL,
then calls `SYN.Accept`, which waits for the peer's ACK. Nothing bounds that
wait.

- **Measured:** a peer that sent one SYN and went silent held `Accept` for
  2 min 7 s. In that time it held a session slot and a PostgreSQL backend
  waiting for a startup packet.
- gVisor stores `TCPSynRetriesOption` but never applies it, so no option fixes
  this.
- passt caps handshake retries, then resets the connection.
- **Fix:** start a timer of `setupTimeout` before `Accept` that closes the
  session with reason `handshake timeout`. Count handshaking sessions apart
  from open ones in `Stats`.

**Built.** `Accept` takes a deadline, and `HandleSYN` passes
`setup_timeout_ms`. At the deadline the helper wakes gVisor's handshake wait,
which then resets the endpoint, and the session releases its slot and backend
connection. `Stats` counts these as `HandshakeTimeouts`; the status packet
doesn't carry the count yet. `TestHandshakeTimeout` cuts the link after the
SYN and expects `Accept` to return in 0.4–2 s with a 500 ms bound; it returned
in 0.5 s.

## 3. Export the stack's counters

The helper reports tunnel and session counters, but none from gVisor. In
particular, the forwarder drops a SYN beyond `maxInFlight` and only
increments `Stats().TCP.ForwardMaxInFlightDrop`.

- **First, logs:** report `ForwardMaxInFlightDrop`, `Retransmits`,
  `Timeouts`, `ResetsSent`, `EstablishedTimedout`, `SegmentSendErrors` and
  `CurrentEstablished`. Log them at shutdown and when they change.
- **Later, SQL:** adding them to `pg_connect_stats()` needs a new status
  packet, because `PGCS0001` has one spare word. That is a contract change on
  both sides.

## 4. Log TCP info when a session closes

LKL gets `ss` for free. The closest equivalent in gVisor is
`tcpip.TCPInfoOption`: RTT, RTTVar, RTO, state, congestion window and
reordering.

- **What to change:** add `Conn.Info()` in
  `helper/internal/netstack/forwarder.go`. Add those values, the peer port, the
  duration and a session ID to the `session closed` line.
- **Why:** the line then answers "why was this session slow or ended", and its
  4-tuple matches a packet capture (lesson 10).

## 5. Scripted packet tests

gVisor tests its stack against Linux with packetdrill and packetimpact. These
need root and a socket interface, which our forwarder doesn't have. Instead,
the device's `Write` and `Read` can take hand-built IPv6 packets with no second
stack.

Cases worth pinning:

- A SYN from a prefix with no rule gets an RST with the right sequence numbers.
- A SYN sent again during the backend dial doesn't reach the handler twice.
- A SYN over `maxInFlight` is dropped and counted.
- A bare ACK for an unknown flow gets an RST.
- An RST is never answered with an RST.
- `Abort` sends one RST and nothing after it.

Today `TestSYNHandlerRejectIsRST` only infers the RST from how fast the
refusal arrives.

## 6. Pin gVisor's slow-reader behaviour

The helper sets a user timeout of 4 × keepalive. gVisor's source suggests
that the timeout might end a live client that stops reading for longer.

- **Measured** with a 1 s keepalive and a 4 s user timeout:
  - A reader paused for 30 s survived and received all 8 MiB.
  - A peer that paused and then vanished was ended 1 s after it vanished.

Keep both runs as tests, together with the stall probe from lesson 1, so a
gVisor bump can't change this unnoticed. Seastar's loopback socket error
injector suggests the shape: a stall, one-shot failure and abort switch for
each direction of the test link.

## 7. Loss recovery

Our pinned gVisor defaults to Reno with SACK and RACK.

- [gVisor #16670](https://github.com/google/gvisor/issues/16670) lists this
  exact configuration among open recovery problems, with fixes in
  [#15432](https://github.com/google/gvisor/issues/15432) and
  [#16081](https://github.com/google/gvisor/issues/16081), both open.
- [tailscale #21946](https://github.com/tailscale/tailscale/issues/21946)
  reports transfers that retransmitted one or two segments every 200 ms for
  5–28 s after a burst loss. tailscale now sets `TCPRecovery(0)` and CUBIC.
- QUIC drops datagrams when its congestion window is full, so burst loss is
  likely on our path.

Add a link endpoint that drops N packets in a row during a 2–4 MB transfer,
compare the four combinations, then choose.

*Update, December 28, 2026:* a 300 ms outage ended a busy session with RACK on,
and cost 0.3 s with RACK off, so the helper turned RACK off.
[Why bulk transfers stalled](gvisor-stall.md) has the cause and the numbers.

## 8. Bound per-connection memory

- **Defaults:** gVisor auto-tunes both buffers up to 4 MiB, a theoretical
  512 MiB at 64 connections.
- **Trap:** `tcp.NewForwarder(s, 0, …)` gives every forwarded connection a
  1 MiB receive buffer. Stack-wide receive options don't apply to forwarded
  connections, so pass the same default as `rcvWnd`.
- **Proposal:** try a range such as 4 KiB / 256 KiB / 1 MiB for both
  directions.
- **Check before choosing:** COPY throughput at a realistic RTT.

## 9. Restrict the helper

The helper parses untrusted QUIC and TCP as the `postgres` user. passt drops
privileges in stages and publishes a checklist of its security claims.

- **Adopt now:** `prctl(PR_SET_NO_NEW_PRIVS)` in the C child before `execv`.
  It is one line.
- **Try:** Landlock through raw syscalls, with no new dependency:
  - read-only access to the policy, key and configuration files;
  - with ABI 4 or later, TCP connect only to the backend port.
- **Skip:** a seccomp allowlist. The Go runtime's syscalls change too often.

## 10. Packet capture, off by default

On the host, tcpdump sees only QUIC. gVisor's `link/sniffer` can wrap the
endpoint and write a pcap of the inner packets.

- **Defaults:** off, headers only, file mode 0600.
- **In our pinned version:** set `sniffer.LogPackets` to 0, or it also logs a
  text line for every packet. Give it a writer that never fails, because a
  failed write panics.

## 11. Reset when the backend resets

`pipe` closes with a FIN on any copy error. A backend reset therefore reaches
the peer as a clean close after queued data. On `ECONNRESET`, abort the peer
side, and set linger 0 on the backend when aborting a session. PostgreSQL's
framing already detects truncation, so the gain is clearer logs on both ends.

## 12. CPU and memory on a database host

- gVisor starts one TCP processor per `GOMAXPROCS`, and the helper never sets
  it. Try a cap of 2–4, and measure CPU and p99 latency.
- Measure heap and RSS per idle session. That turns `max_connections` into a
  documented memory bound.

## What we don't copy

- **Embedding the Linux stack (LKL).** It brings CGo, a kernel build and the
  GPL. Its upstreaming has taken years. gVisor is already the mature choice
  for Go.
- **Kernel bypass, per-core RSS, timer wheels and lock-free per-core queues**
  (Seastar, mTCP). These are for throughput or need a NIC we don't have.
- **passt's splice path, `TCP_REPAIR` migration, ACK pacing, flow table and
  allocation-free design.** These need kernel sockets, are for throughput, or
  are C memory-safety patterns that Go doesn't need.
- **Moving the data path into IPC (nstack) or into the postmaster with
  `LD_PRELOAD` (frebib).** Our contract already has a version word, sequence
  numbers, staleness and parent-death handling, which nstack lacks. Data stays
  on kernel loopback.
- **A general sysctl-style tunables passthrough.** It widens the contract for
  little gain.

Several defaults are already right: SACK and receive-buffer moderation are on
(the comment at `tun.go:72` that says SACK is off by default is stale), Nagle
is off, DAD and promiscuous mode are off, `CreateEndpoint` failures get an RST,
and the backend is dialed before the handshake completes.

## Knowledge library

The library had little on TCP internals. *Network Programming With Go* (pp.
123–124) describes the two failure modes that lessons 1, 6 and 11 test: a
receiver that stops reading drives the window to zero, and a side that never
closes leaves sockets in `CLOSE_WAIT`.
