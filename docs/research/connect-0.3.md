# Datum Connect at the end of December 2026

[Research notes](README.md) · [Documentation](../README.md)

This is a desk study from December 24, 2026. It records what changed in Datum
Connect after December 10, when the helper last pinned connect-go, and what
pg-connect should take from it. Nothing here was built or run against Datum
Connect. Statements marked *inferred* are interpretations of the source, not
observations.

We read these sources at their `main` branches on December 24:

| Source | What it is | Change since December 10 |
| --- | --- | --- |
| [datum-cloud/connect](https://github.com/datum-cloud/connect) | The control plane, the `datumctl connect` plugin and `connectd` | Releases v0.1.0 (Dec 15) to v0.3.0 (Dec 23); about 100 merged pull requests |
| [datum-cloud/connect-go](https://github.com/datum-cloud/connect-go) | The Go SDK the helper uses | 23 commits after the helper's pin, `a1272fbd0701` |
| [datum-cloud/connect-rust](https://github.com/datum-cloud/connect-rust) | A Rust SDK with a C library; Python and Node wrap it | New since early December; no release yet |
| [datum-cloud/galactic](https://github.com/datum-cloud/galactic) | The MASQUE gateway | Session end reasons, liveness, limits, workload identity |
| [datum-cloud/docs](https://github.com/datum-cloud/docs) | The public guides | The `join-networks` guide for v0.1.0 |

## What didn't change

The device contract that pg-connect relies on still holds:

- A `Connector` holds the device's Ed25519 key. A `ConnectNetworkBinding` ties it to
  a `ConnectGateway` and a network.
- The device signs a `dck1` token for each attempt, with the gateway host as its
  audience. Neither the daemon's token code nor connect-go's changed the format.
- Each `Connector` gets its own `/96`, and the device uses the prefix plus one.
- `transport.authority` and `transport.vpcSelector` in the binding status are the
  tunnel settings.

## What changed

### The binding reports more

Since v0.2.0 and v0.3.0, a Ready binding also shows:

- `status.assignedAddress`: the device's address, the `/96` prefix plus one
  ([connect#250](https://github.com/datum-cloud/connect/pull/250),
  [#270](https://github.com/datum-cloud/connect/pull/270)). The v0.3.0 source
  writes it without a prefix length on a demand gateway and with `/128` on a
  managed network. On 2026-12-24 the service wrote the binding's `/96` instead,
  equal to `networkPlan.expectedPrefix`, while the device used the prefix plus
  one. A reader has to accept all three.
- `status.routes`: the same routes as `networkPlan.destinationPrefixes`.
- A `Connected` condition, with reasons `SessionOpen`, `NoSession` and `NotReady`,
  and `status.session` with the transport (`h3` or `h2`) and the time the session
  opened ([#251](https://github.com/datum-cloud/connect/pull/251)). The gateways
  need a release that reports sessions; without one, every binding reports no
  client.
- New reasons while a binding isn't Ready, among them `AddressQuotaExceeded`,
  `AuthorizationPending` and `RoutesChanging`. When the project's address quota
  refuses a device, the controller retries after 1 minute, slowing to every 5
  ([#266](https://github.com/datum-cloud/connect/pull/266),
  [#271](https://github.com/datum-cloud/connect/pull/271)).

### Keys and revocation

- The binding is the grant. Deleting a binding revokes the key on that gateway;
  deleting the `Connector` revokes it everywhere
  ([#166](https://github.com/datum-cloud/connect/pull/166)).
- A second `Connector` with a public key that the project already uses gets no
  access, even after the first is deleted
  ([#172](https://github.com/datum-cloud/connect/pull/172)).
- Each `Connector` holds two `/96` address claims at each location that serves its
  gateway. Deleting the binding frees none of them; deleting the `Connector` does.
  `pg-connect-helper unregister` already deletes the `Connector`.

### The gateway

These changes are in the gateway's repository. We didn't confirm which are
deployed.

- A session can end with a reason: another client took over (1), the grant was
  revoked or expired (2), or the same client replaced its session (3)
  ([galactic#1730](https://github.com/datum-cloud/galactic/pull/1730)).
- The gateway pings a silent client and drops it after about 25 seconds on HTTP/3
  and 20 on HTTP/2 ([galactic#1870](https://github.com/datum-cloud/galactic/pull/1870)).
  The helper's QUIC keepalive is every 10 seconds.
- A grant stays for 10 seconds after a disconnect, so a quick reconnect keeps it
  ([galactic#1767](https://github.com/datum-cloud/galactic/pull/1767)).
- A request with a contract version the gateway doesn't support gets a 400
  ([galactic#1728](https://github.com/datum-cloud/galactic/pull/1728)).
- Each gateway process takes at most 40 connections from one source, where an IPv6
  `/64` counts as one source, and 128 in all
  ([galactic#1726](https://github.com/datum-cloud/galactic/pull/1726),
  [#1733](https://github.com/datum-cloud/galactic/pull/1733)). Many servers behind
  one NAT address share that limit.

### connect-go

The 23 commits after the helper's pin add:

- **A fresh token when moving back to HTTP/3.** After a fall back to HTTP/2, the
  pinned SDK tries HTTP/3 again with the token the run started with
  (`masque/driver.go`, `d.dial(ctx, cfg, HTTPH3, token)`). The helper's tokens
  last 120 seconds. *Inferred:* a helper that stays on HTTP/2 for more than 2
  minutes sends an expired token on its next HTTP/3 try. `main` fetches a new
  token for each try (`moveBackToken`).
- **HTTP/2 stays up when a move back to HTTP/3 is refused** (`77253765`).
- **The gateway's reason for a refusal**, from its `Proxy-Status` header
  (`0e031dd0`).
- **A Connector key credential**, `credential.NewConnectorKey` (`96636945`). It
  signs the same token as the helper's own `dck1` signer. It also retries a 401
  before the tunnel is up for 30 seconds, then reports the key revoked; a 403 is
  revoked at once.
- **A userspace network device**, `netstack.New` (`41b5b103`), which aborts
  connections on a replaced address (`77b11c45`). See below.
- **Contract version 0.3** (`internal/core/core.go`), and Go 1.27.5.

### Private DNS

Private DNS now reaches joined devices without a workload on the network. When DNS
is added to a network after a device joined, the gateway's key for that device is
rewritten, and the device's status asks for `join` again
([connect#273](https://github.com/datum-cloud/connect/pull/273)). Every network
still routes `fd53::53`, so a device can use private DNS on one network only
([connect#212](https://github.com/datum-cloud/connect/issues/212)).

### The CLI plugin

From v0.1.0 the `datumctl connect` plugin joins a whole machine to a network:
`datumctl connect up`, then `datumctl connect join NETWORK`. Its commands for
sharing and dialing services are gone. `connectd tunnel`, which our
[first connection guide](../first-connection.md) uses, is still there.

### Workload identity

The control plane and gateway can now admit a workload by a short-lived token from
its platform (an OIDC JWT) instead of a `Connector` key. The code is merged and off
by default. A workload gets a `/112` for each session, from a shared pool, and its
session ends when the token expires. The source is Galactic's
`docs/designs/masque/workload-identity.md`.

## What pg-connect should adopt

In order of value for the effort:

1. **Move to connect-go `main`.** It fixes the expired token on a move back to
   HTTP/3, keeps HTTP/2 up when that move fails, and logs the gateway's reasons.
   Work: the `go 1.27.5` directive, and the test-only patch
   (`helper/patches/masquetest-test-hooks-connect-go.patch`), which no longer applies.
   `masquetest` now checks Connector keys itself (`Options.AuthorizedKey`), so the
   patch can shrink. Check live that the gateways accept contract 0.3.
   Done locally; the live check is still to run.
2. **Use `credential.ConnectorKey` for the token.** It replaces the helper's signer
   and adds the 401 and 403 handling. Check that a refused key still ends in exit
   code 3 (`credential_revoked`) and that the 30-second retry fits the worker's
   backoff ([helper contract](../helper-contract.md)).
   Done: a 403 ends the helper with exit code 3 at once; a 401 is retried for
   30 seconds inside the helper, so the worker sees no restart.
3. **Show the gateway's view of the session.** `register` and
   `pg_connect_configure_from()` can take `status.assignedAddress` instead of
   computing it. A status check can read `Connected` and `status.session` from the
   binding, so an operator sees whether Datum counts the server as connected, and
   over which transport.
   Done: `register` and `pg_connect_configure_from()` read `assignedAddress`, and
   `pg-connect-helper status` shows the session. Live on 2026-12-24, through a
   gateway created on 2026-12-16, the binding said `Connected=False`
   (`NoSession`) and had no `status.session` for 5 minutes while the helper was up
   over HTTP/3 and carried traffic. The condition can't yet stand in for the
   server's own readiness.
4. **Upgrade gVisor.** connect-go pins the same gVisor as the helper
   (`v0.0.0-20250503011706-39ed1f5ac29c`). The soak's one stalled bulk copy comes
   from that stack ([the helper's limits](../security.md#what-it-costs)). Upstream has
   since fixed lost tail probes, zero-window probes that never fire, and dropped
   small segments. The current `go` branch builds with two small changes in
   `helper/internal/netstack`: the `TransportEndpointID` fields are now
   `netip.AddrPort`, and an address prefix is now `netip.PrefixFrom(ip, ip.BitLen())`.
   Run `TestBulkStress` with the old and new stacks before switching.

   Not adopted: the newer stack stalls more. On 2026-12-24, `TestBulkStress` ran
   on four Datum Compute instances (`datumcloud-d1-standard-2`, which reported 2
   CPUs), each alternating the two stacks in 25-round batches for 23 minutes.
   gVisor `go` branch `v0.0.0-20261224034646-b1507870c4d3` against the pinned
   `v0.0.0-20250503011706-39ed1f5ac29c`:

   | Buffers | Loss | Stack | Rounds | Stalls | Seconds per round |
   | --- | --- | --- | --- | --- | --- |
   | 1 MiB (the helper's) | 0.1% | pinned | 675 | 0 | 0.80 |
   | 1 MiB (the helper's) | 0.1% | newer | 570 | 7 | 1.02 |
   | 1 MiB (the helper's) | 1% | pinned | 650 | 0 | 1.51 |
   | 1 MiB (the helper's) | 1% | newer | 602 | 1 | 1.35 |
   | gVisor's default | 0.1% | pinned | 603 | 7 | 1.00 |
   | gVisor's default | 0.1% | newer | 435 | 17 | 1.31 |

   A stall in either stack left the sender with nothing blocked in a write: it had
   queued the whole transfer, and the bytes never reached the receiver. With the
   helper's 1 MiB buffers, the pinned stack didn't stall in 1,325 rounds here; the
   soak saw 1 stall in 482. The cause is still inside gVisor's TCP; the upgrade
   is on the local branch `gvisor-upgrade` for a later look.

   *Update, December 28, 2026:* the cause is RACK loss detection after a
   retransmission timeout, and a user timeout measured from a stale
   retransmission. Both are in the newer stack too. The helper now turns RACK off
   and enforces the user timeout itself; see
   [Why bulk transfers stalled](gvisor-stall.md).
5. **Test three reconnects live.** That the helper treats each as routine and keeps
   its exit codes:
   - the session that ends when private DNS is added to a network;
   - a 503 with a retry delay while the gateway still holds the old session;
   - session end reason 3, the same client replacing its session, which isn't a
     takeover (exit code 4).

   Done locally: `helper/scripts/integration.sh` section 9b drives each against
   the test provider. A plain end and reason 3 reconnect, reason 2 reconnects at
   once with a new token, a 503 with `Retry-After: 6` is retried 6 seconds later,
   a 401 is retried until the key is accepted, and reason 1 ends the helper with
   exit code 4. The live check is still to run.
6. **Lead the client guide with `datumctl connect join NETWORK`**, and keep
   `connectd tunnel` for a machine without the plugin.

## Single-use key tokens (December 28)

Galactic v0.14.0, released on December 28, makes a gateway accept each Connector
key token once ([galactic#1987](https://github.com/datum-cloud/galactic/pull/1987)).
The gateway's authority remembers each token it admitted until the token can no
longer be valid. It answers a repeat with 503, `Proxy-Status` details
`authority: token_in_use`, and a `Retry-After` of 1 to 30 seconds, before it
touches the connector's live session. It also refuses a token issued before the
authority started. It spends the token when it authorizes the request, so when
HTTP/3 fails after that, for example on the path MTU probe, the HTTP/2 try of the
same attempt sends the same token and is refused. The client waits and signs a
new one.

What that does to each helper, read in connect-go and run against the test
provider (`helper/scripts/integration.sh` section 9c, with the provider spending
each token and HTTP/3 refused):

| Helper | First attempt | Move back to HTTP/3 |
| --- | --- | --- |
| connect-go `5621ad653405`, Connector key | HTTP/3 spends the token, HTTP/2 is refused as a repeat, up on HTTP/2 2 seconds later (the `Retry-After`) with a new token | Signs a new token; back on HTTP/3 26 seconds after HTTP/3 was allowed again |
| connect-go `a1272fbd0701` (0.2.0 and the `hardening` branch) | The same | Sends the first token again; refused, stays on HTTP/2 and tries again 1 minute later, then 2, up to 15 |

On the older connect-go, a tunnel that falls back to HTTP/2 stays there; the
tunnel keeps working. *Inferred* from the source, not run: once the first token
expires, the move back gets a 401 instead, and the client reconnects with a new
token, on HTTP/2 again while HTTP/3 backs off. Before this change, the move back
succeeded while the first token was still valid.

`pgc-harness tokenreuse` asks a gateway the same question directly: it opens a
session with a token, closes it, sends the token again, then a new one. Stage T of
`test/live/run.sh` runs it with the server's key before the server starts.
On 2026-12-28 at 18:15Z the gateway still admitted the used token over HTTP/2, so
the change hadn't reached it yet. Run stage T again to see when it does.

## What pg-connect shouldn't adopt

- **connect-go's network device in place of the helper's.** `netstack.Device`
  accepts a TCP connection before the caller sees it, so the helper couldn't refuse
  a peer at the SYN by its source prefix. It has no per-connection keepalive or user
  timeout, no buffer settings, and no stack statistics. It also pins the same
  gVisor. Asking upstream for a SYN hook and per-connection options is the way to
  drop the helper's fork later.
- **The Rust C library inside the extension.** `libdatum_connect` has a C header and
  a packet-callback device, but no TCP stack, so the helper's stack would still be
  needed. It runs its own threads, which must never call into PostgreSQL. A crash
  in it would end the worker, and the postmaster would then reset every backend;
  today a crash costs one helper restart. The extension would also lose the
  helper's Landlock and seccomp confinement and its memory limit.
- **Workload identity for a server.** A new address for each session, and a session
  that ends when the token expires, would leave peers without a stable address to
  dial. *Inferred:* it could suit a client, or the gateway sketched in
  [Where the tunnel ends](edge-mode.md), which dials out. See
  [Workload identity and pg-connect](workload-identity.md).

## Still open upstream

- [connect#237](https://github.com/datum-cloud/connect/issues/237): a binding stays
  `ConnectorNotFound` after its `Connector` is recreated with the same key.
  `pg-connect-helper register` works around it by recreating the binding. On
  December 28 it didn't happen: the binding went from `ConnectorNotFound` to
  `AuthorizationPending` in 2.5 s and to `Ready` 20.5 s after the `Connector`
  came back. A new binding was `Ready` in about 9 s, so the workaround stays;
  it is still the quicker path.
- [connect#233](https://github.com/datum-cloud/connect/issues/233): a controller
  restart drops live tunnels.
- [connect#148](https://github.com/datum-cloud/connect/issues/148):
  `ConnectConnectionPolicy` isn't enforced for these gateways; each policy reports
  `Enforced=False`.
- [connect#212](https://github.com/datum-cloud/connect/issues/212) and
  [#235](https://github.com/datum-cloud/connect/issues/235): private DNS for more
  than one network, and zones other than `datum.internal`.
