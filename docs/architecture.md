# Architecture

[Documentation](README.md) · [Project overview](../README.md)

pg-connect makes a PostgreSQL server a device on a Datum
[gVPC](https://www.datum.net/docs/galactic-vpc/overview). Peers on the
network open ordinary TCP connections to the device's IPv6 address, port 5432.
The PostgreSQL protocol, TLS, and login are unchanged.

```mermaid
flowchart LR
  peer["Workload or joined device"] <-->|"gVPC"| gw["Connect gateway"]
  gw <-->|"MASQUE CONNECT-IP over HTTP/3 or HTTP/2"| helper["pg-connect-helper"]
  subgraph server["Database server"]
    pm["postmaster"] -.->|starts| worker["pg_connect supervisor"]
    worker -.->|"starts, watches (fd 3), configures (fd 4)"| helper
    helper <-->|"TCP from 127.0.1.x"| db[("PostgreSQL backend")]
  end
```

## What comes from Datum and what pg-connect adds

| Layer | Provided by |
| --- | --- |
| Private network between locations | gVPC, which runs on [Galactic](https://www.datum.net/docs/platform/galactic) |
| Managed entry point to the network | A Datum Connect gateway (`ConnectGateway`) |
| The database's identity and its membership in the network | A `Connector` and a `ConnectNetworkBinding`, which `register` creates |
| Tunnel, reconnects, and HTTP/3 to HTTP/2 fallback | [connect-go](https://github.com/datum-cloud/connect-go), linked into the helper |
| Device key tokens, TCP/IP stack, peer admission, and loopback mapping | The pg-connect helper |
| Start, restart, stop, and SQL status | The pg-connect extension |

[`connectd`](https://github.com/datum-cloud/connect), Datum's own daemon, uses the
same SDK to join a whole machine through a TUN device. pg-connect replaces the TUN
device with a userspace TCP/IP stack, so only PostgreSQL's port is on the network
and nothing runs as root.

## Processes

- **The postmaster** registers a background worker, `pg_connect supervisor`,
  when `pg_connect` is preloaded and `pg_connect.enabled` is on. Only
  `enabled`, `database`, and `helper_path` are fixed at server start.
- **The worker** gets the setup. In a SQL setup, it starts a short-lived worker
  that reads the extension's tables in `pg_connect.database` and passes the setup
  back through shared memory, at start and after each committed change. The
  supervisor itself never connects to a database. In a setup in `postgresql.conf`,
  it reads the settings and checks the files.
- **The worker** then checks the helper binary, and forks and execs the helper:

  ```text
  pg-connect-helper pgc-supervised-v2 --status-fd 3 --config-fd 4
  ```

  The helper's stdout and stderr go to the server log. If the worker dies, the
  kernel kills the helper.
- **The helper** takes its settings from fd 4, so they never appear on a command
  line. It reports on fd 3, a datagram socket. It sends `S` once its
  settings and files are valid, `R` once it serves its address, and a `PGCS0002`
  statistics packet every second. The worker sets `pg_connect_ready()` on
  receipt of `R`. It keeps the latest valid sample for `pg_connect_stats()`.
  A sample older than 3 seconds is `stale`.

The worker restarts the helper after every exit, with a backoff of 1, 2, 4, 8,
16, then 30 seconds, reset after 60 seconds alive. Each start is a new
generation with fresh counters. The one exception is exit 4: another client
took the session with the same key. The worker then parks instead of
restarting, so that the two clients don't take the session from each other
indefinitely.
[Operations](operations.md#exit-codes-and-what-the-supervisor-does) lists the
exit codes.

Signals:

- A committed SQL change, or `pg_reload_conf()`, makes the worker read the setup
  again and send it to the helper. The helper applies new peers, the TLS check,
  limits, and timers while sessions stay open. For other settings, such as the
  gateway or the key, the worker restarts the helper.
- SIGINT to the worker restarts the helper.
- At server shutdown the worker sends SIGTERM. The helper stops accepting,
  lets sessions finish for up to `drain_timeout_ms`, then resets the rest. The
  worker kills it 2 seconds after that.

`CREATE EXTENSION` only adds the SQL functions to one database. The worker and
the helper belong to the cluster. In a SQL setup, dropping the extension in
`pg_connect.database` stops the tunnel; in a setup in `postgresql.conf`, it doesn't.

The full interface is in the [helper contract](helper-contract.md).

## Data path

1. The helper connects to the Connect gateway named by `pg_connect.authority`
   over HTTP/3 (UDP 443), or HTTP/2 (TCP 443) if HTTP/3 fails or
   `pg_connect.http = h2`. The tunnel is connect-go's implementation of
   MASQUE CONNECT-IP ([RFC 9484](https://datatracker.ietf.org/doc/rfc9484/)).
2. Connect assigns the device's `/96`. The helper serves the first address after
   the prefix (prefix plus one) on `listen_port` (5432). It uses the gVisor
   TCP/IP library inside the Go process. No container sandbox, host TUN
   device or kernel route is required.
3. IP packets arrive as CONNECT-IP datagrams. When a SYN arrives, the helper
   decides before it answers:
   - a source that matches no admitted prefix gets a reset;
   - limits are checked: `max_pending`, `max_connections`,
     `max_connections_per_peer`. A refusal is a reset;
   - the helper connects to PostgreSQL (`backend_address`, `127.0.0.1:5432`)
     from the prefix's loopback address, within `setup_timeout_ms`. If that fails,
     the peer gets a reset.
4. The helper checks the address and the admitted prefixes again in case either
   changed during the dial. If both still allow this connection, it completes the
   peer handshake.
5. In a SQL setup, the helper reads the peer's first message, within
   `setup_timeout_ms`, and refuses a session that doesn't start TLS. See
   [the TLS check](helper-contract.md#the-tls-check). Then it copies data in both
   directions.

A peer refused at the initial policy or limit check never reaches PostgreSQL.
PostgreSQL sees the rule's loopback source in `inet_client_addr()`. Peers
that share this address also match the same source address in `pg_hba.conf`.

The helper detects a peer that vanishes by TCP keepalive and a TCP user timeout,
both based on `keepalive_ms`. See
[when a peer disappears](configuration.md#when-a-peer-disappears).

If Connect changes the device's address, the helper closes the sessions on the
old address and serves the new one. The address stayed the same across helper
and server restarts in the live tests.

## Credentials

- **Device key.** An Ed25519 seed. In a SQL setup, `pg_connect_public_key()`
  creates it in the table `pgconnect.settings`, which only a superuser can read.
  Physical backups and standbys hold it; `pg_dump` and logical replication don't.
  The worker passes it to the helper over fd 4. In a setup in `postgresql.conf`,
  `pg_connect.key_file` holds it (64 hex characters, mode 0600, owned by the
  PostgreSQL OS user), and `register` creates it; Datum's `connectd` reads the
  same format.
- **Tokens.** For each connection attempt the helper signs a fresh `dck1`
  token with the key, bound to the gateway and the `vpc`, valid for 120
  seconds. The key itself never leaves the server.
- **No Datum API access at runtime.** Only `register` and `unregister` call the
  Datum API, with a service account file or an access token that you give them.
  They can run on another machine. The running helper holds no Datum account
  credential.
- **Gateway TLS.** The helper verifies the gateway's certificate against the
  system roots, or `pg_connect.ca_file`.
- `pg_connect.grant_file` is an alternative to `key_file`: a bearer grant,
  read again on every attempt. The local test provider uses it.

## Trust boundaries

- **Connect** decides which devices join the network. Deleting a device's
  binding or Connector cuts it off.
- **The admitted prefixes** trust the source address of each packet, as the network
  delivers it. It decides who may reach PostgreSQL's port. It is not a
  cryptographic identity at the database.
- **PostgreSQL** still decides who logs in and what they may do. Use
  `hostssl` rules and clients with `sslmode=verify-full`. TLS runs end to end
  between the client and PostgreSQL; the helper and Connect see only encrypted
  bytes. In a SQL setup, the helper refuses sessions that don't start TLS.
- **A restored copy** of the data holds the device key. `pg_connect.autostart`
  keeps it from starting the tunnel by itself and taking the session from
  production. See [restored copies and failover](configuration.md#restored-copies-and-failover).
- **The helper runs as the PostgreSQL OS user**, and then confines itself: no new
  privileges, not dumpable, and Landlock and seccomp where the kernel offers them.
  See [the helper's limits](security.md).
- **OAuth tokens** (optional, PostgreSQL 18+) go from the validator module to
  the helper over a Unix socket. Both ends check that the other runs as the same
  user. See [authentication](authentication.md).

## Not supported

- IPv4 device addresses. The helper exits if Connect assigns one.
- Running two servers at once. Two servers with the same key take the session
  from each other; one parks. A standby isn't a Connect device until it's
  promoted, and `pg_connect.autostart` decides whether it then starts the tunnel.
- Automatic private DNS names. Connect doesn't name devices, so use
  `register --dns-name` to publish one.
- Session migration. A helper restart resets its tunnelled sessions, so a lost
  reply to `COMMIT` can leave the outcome unknown to the client.
- A different limit for each prefix (`max_connections_per_peer` applies
  to every prefix alike), idle timeouts, and admission by anything other than
  an IPv6 source prefix.
- Platforms other than Linux, and managed PostgreSQL services that do not allow
  `shared_preload_libraries` and a helper binary.

For the reasons behind the design, see the [design notes](research/design-notes.md).
