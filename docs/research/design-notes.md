# Design notes

[Research notes](README.md) · [Documentation](../README.md)

This page records why pg-connect looks the way it does, the alternatives we
dropped, and the local measurements behind some of its defaults. For how it
works today, see [Architecture](../architecture.md) and the
[helper contract](../helper-contract.md).

## Goal

The database joins the network, not the other way round. Every workload on a
Datum gVPC can then reach PostgreSQL without extra software. The server side
must need:

- no sidecar process to run, and no standalone gateway
- no TUN device, no root and no `CAP_NET_ADMIN`
- no change to how PostgreSQL does TLS, login and permissions

Throughput is not a goal. The aim is secure network access across boundaries
that isn't pathologically slow.

## pg-iroh and pg-connect

pg-connect follows pg-iroh's shape:
the extension's background worker supervises a helper process, and each peer
connects to PostgreSQL from its own loopback source address. The transport
differs:

| | pg-iroh | pg-connect |
| --- | --- | --- |
| Model | An application dials a key | The database joins a network |
| What is carried | A QUIC stream per session | IPv6 packets, with TCP inside |
| Server identity | Iroh endpoint ID | A stable `/96` bound to an Ed25519 key |
| Peer identity | Authenticated endpoint ID, end to end | Source `/96`, enforced by the provider |
| Encryption to the database | Iroh QUIC end to end, plus PostgreSQL TLS | MASQUE TLS to the provider only, so **PostgreSQL TLS is the end-to-end layer** |
| Client needs | The Iroh SDK or a forwarder | Nothing, if it's already on the gVPC |

## A userspace TCP stack

Two throwaway spikes asked whether an unprivileged process can serve
PostgreSQL over Connect without a TUN device. Both said yes.

- **Rust, smoltcp.** Real PostgreSQL over a MASQUE session to a test provider.
  TLS, `COPY` both ways (checksums matched), cancel requests and HTTP/2 all
  worked.
  - Congestion control had to be on, or `COPY` stalled.
  - The packet pumps had to run in their own tasks, so the stack never blocks
    on the tunnel.
  - The test harness had to be a separate binary, because test hooks leak in
    through features.
- **Go with the gVisor TCP/IP library.** connect-go's device is a wireguard-go `tun.Device`, so
  wireguard-go's gVisor netstack plugs straight in and returns a real
  listener. That became the helper.

We chose Go for these reasons:

- The netstack comes nearly free.
- Datum's control plane and its API types are Go.
- connect-go is Apache-2.0.

The C extension supervises a separate process either way, so the language
doesn't matter at that boundary. The cost of the choice: Datum's own
production client is a different implementation, so provider quirks may show
up there first.

## Three layers, each with its own job

1. **Network.** The database is a Connect device in the user's project. It
   signs its own `dck1` tokens with its private key, so no other secret is
   stored. Who may create the device is Datum IAM's decision. Revoking it is a
   Connect operation. Only `register` talks to the Datum API; the running
   helper never does.
2. **Admission.** The provider makes sure a packet's source is inside its
   device's `/96`. That makes a source prefix a usable identity.
   - The helper checks each SYN against the policy file before any PostgreSQL
     byte flows.
   - It then connects to PostgreSQL from the loopback source the policy names,
     so `pg_hba.conf` can apply rules per peer.

   We first planned rules that name Datum objects (a Connector, a region) and
   resolve them through the API. That would put an API credential in the
   running helper. Raw prefixes don't need one, so we started there.
3. **Login.** PostgreSQL does it, as always.
   - TLS with `verify-full` is mandatory, because the tunnel ends at the
     provider.
   - SCRAM works with every driver.
   - On PostgreSQL 18, the optional `pg_connect_oauth` validator lets people
     log in with a Datum token.

## Supervision

- **Park on session replacement (exit 4).** Two servers sharing one key take
  the session from each other.
  - In a local test, two supervisors restarting on exit 4 fought forever. They
    made about 12 exits in the first minute, then a takeover about every
    30 s, and each takeover killed every session on the loser.
  - Restarting can only fight, so the supervisor parks until
    `pg_reload_conf()` or a restart.
- **Close the device before the session manager.** A local test found the
  helper could hang on exit with live sessions. The TCP stack blocked
  writing a reset into a tunnel pump that had stopped reading. Closing the device first fixed
  it, and exits now take about 0.1 s.
- **Other exits restart with a backoff** of 1, 2, 4, 8, 16, then 30 s. Live
  runs saw exactly that ladder.

## Address changes and dead peers

Local tests against connect-go's test provider measured what happens when the
device's address changes mid-session:

- **Peers can't be told.** connect-go drops packets whose source is outside
  the current prefix, so resets for the old address never leave. The helper
  closes the backend side at once. Each remote client finds out only from its
  own timeouts.
- **What finds a dead connection:**
  - Server `client_connection_check_interval` (500 ms to 1 s) ends a
    long-running statement whose client is gone. Without it, a `COPY` ran to
    the end.
  - Client keepalive finds an idle or read-only connection.
  - Only `tcp_user_timeout` finds a client that keeps sending. Keepalive never
    runs while data is unacknowledged.

The same applies on the server side for a peer that vanishes (a revoked
client). The live runs showed the server's own tunnel stays up, so silence is
its only signal. The helper therefore sets keepalive (default 5 s) and a TCP
user timeout of four times that on every peer connection. See
[Connect findings](connect-findings.md#the-tunnel) for the measured effect.

## DNS

MASQUE doesn't need DNS: the helper dials the gateway host from the binding.
DNS matters for one thing, PostgreSQL `verify-full`, which checks the name the
client used against the server certificate. There are three options:

- an IP address in the certificate's SAN
- any name, with `hostaddr` set to the device address
- a private name, published with `register --dns-name`

pg-iroh has no such question, because its clients dial keys.

## Keep test code out of the product

The harness needs a patched test provider and test hooks. `go.harness.mod` and
the `harness` build tag keep them in test builds only, and
`helper/scripts/build.sh` fails if they reach the production binary.

## Open questions

These are parked on purpose:

- A per-database OAuth audience, which needs Datum to register OAuth clients.
- An upper bound on revocation time, which was 4 to 57 s in production.
- High availability and standby. One session per key means a standby needs its
  own key and address, and clients then need a name.
- A standalone gateway for databases that can't load an extension. It would
  bring back the sidecar that pg-connect exists to avoid.
- A long soak test.
