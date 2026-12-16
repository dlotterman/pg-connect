![Datum plus PostgreSQL](docs/assets/header.svg)

# pg-connect

A PostgreSQL extension that puts a PostgreSQL server on a Datum gVPC through Datum Connect.

**[Documentation](docs/README.md)**

## Overview

pg-connect makes a PostgreSQL server a device on a [Datum](https://www.datum.net/)
gVPC. Datum Compute workloads and other joined devices reach it at a private
IPv6 address with their normal PostgreSQL client. You run no sidecar process,
and you need no TUN device and no root.

- **PostgreSQL-managed lifecycle.** A background worker starts, watches and stops the helper.
- **Joins the gVPC in userspace.** The helper connects to Datum Connect (MASQUE CONNECT-IP) and runs its own TCP/IP stack on the device's address.
- **Admission by source prefix.** Each matching policy rule selects the loopback address PostgreSQL sees. Use distinct addresses when `pg_hba.conf` must distinguish peers.
- **SQL visibility.** Readiness and tunnel statistics come from SQL functions.

**Status:** experimental. The supervisor is tested on PostgreSQL 15 to 19. End
to end, it was tested on PostgreSQL 18 on Linux against Datum Connect in
production on 2026-12-16. Login with a Datum identity (OAuth) needs PostgreSQL
18 or newer, and is for labs only until Datum offers a per-database audience.
pg-connect is not production ready and has no high availability.

```mermaid
flowchart LR
  wl["Datum Compute workload"] --> gvpc(("gVPC"))
  dev["Joined device"] --> gvpc
  gvpc <-->|"Datum Connect (MASQUE)"| helper["pg-connect helper"]
  subgraph server["Database server"]
    helper <-->|"loopback source from policy"| db[("PostgreSQL")]
  end
```

## Quick start

You need PostgreSQL 15 or newer with its server headers, a C compiler, Make,
Go 1.27.4 or newer, and a Datum project with Connect enabled.
[Installation](docs/install.md) has the details.

Build and install the extension and the helper:

```sh
make PG_CONFIG=/usr/lib/postgresql/18/bin/pg_config with_llvm=no
sudo make PG_CONFIG=/usr/lib/postgresql/18/bin/pg_config with_llvm=no install
```

Register the database as a Connect device. Run this once, as the PostgreSQL OS
user, with `datumctl` on the `PATH` and logged in to the project:

```sh
/usr/lib/postgresql/18/bin/pg-connect-helper register --project my-project --name db1 \
    --key-file /var/lib/postgresql/pg-connect.key \
    --conf-out /etc/postgresql/pg-connect.conf --dns-name db1
```

It creates the device key, publishes `db1.datum.internal` in the network's
private DNS, writes `key_file`, `authority` and `vpc` to the conf
file, and prints the device's address and the network's routes. The project's
network needs a Connect gateway; [first connection](docs/first-connection.md#1-what-you-need-in-datum)
explains how to create one.

Admit peers in a policy file, one `<prefix> <loopback source>` per line. The
rule below admits the whole network. Every workload on it then shares one
`pg_hba.conf` identity, `127.0.1.17`, and one allowance of
`max_connections_per_peer` (8) sessions. Narrow it once you know your peers'
prefixes ([which addresses peers use](docs/first-connection.md#4-admit-peers-in-the-policy-file)).

```sh
echo 'fd12:3456:789a::/48 127.0.1.17' | sudo -u postgres tee /etc/postgresql/pg-connect.policy
```

In `pg_hba.conf`, require TLS for that source and reject other addresses in
`127.0.1.0/24`. Put these lines before any broader rule that could match.

```conf
hostssl all all 127.0.1.17/32 scram-sha-256
host    all all 127.0.1.0/24  reject
```

Enable the cluster worker in `postgresql.conf` and restart PostgreSQL.

```conf
shared_preload_libraries = 'pg_connect'   # append to any existing list
include '/etc/postgresql/pg-connect.conf'
pg_connect.enabled = on
pg_connect.helper_path = '/usr/lib/postgresql/18/bin/pg-connect-helper'
pg_connect.policy_file = '/etc/postgresql/pg-connect.policy'
```

As a database superuser, install the SQL functions in the database you use
for monitoring.

```sql
CREATE EXTENSION pg_connect;
SELECT pg_connect_ready();  -- t once the helper is on the gVPC
```

`pg_connect_ready()` reports startup and stays true while the helper
reconnects. To check the tunnel right now, use:

```sql
SELECT coalesce(pg_connect_ready() AND NOT stale AND listener_bound
                AND state IN ('up', 'fallback'), false) AS tunnel_healthy
FROM pg_connect_stats();
```

That is the server's own view. An authenticated `SELECT 1` from a peer proves
reachability end to end.

`CREATE EXTENSION` only adds the SQL functions. The settings start the worker.
PostgreSQL must already have TLS set up (`ssl = on`).

## Connect from a Datum workload

A workload on the same network connects with any PostgreSQL client, by the
name `register` published:

```sh
psql "host=db1.datum.internal dbname=app user=app sslmode=verify-full sslrootcert=ca.crt"
```

The server certificate must name `db1.datum.internal`. Without `--dns-name`,
use the device address instead, either in the certificate or with `hostaddr`.
[First connection](docs/first-connection.md) shows a complete Compute
workload, and how to connect from another machine.

## See it from SQL

`pg_connect_stats()` shows what the helper is doing. This sample is a real one,
with some columns left out. It comes from the local end-to-end test
(`test/e2e/run.sh`, PostgreSQL 18, against a local test provider rather than
Datum Connect), on 2026-12-16:

```sql
SELECT generation, observed_at, stale, state, transport, address,
       sessions_open, sessions_accepted, refused_no_policy,
       bytes_peer_to_backend, bytes_backend_to_peer,
       policy_generation, setup_latency_ms
FROM pg_connect_stats();
```

```text
-[ RECORD 1 ]---------+------------------------------
generation            | 13505890000
observed_at           | 2026-12-16 20:08:36.290929+00
stale                 | f
state                 | up
transport             | h3
address               | fd00:0:1::1
sessions_open         | 0
sessions_accepted     | 3
refused_no_policy     | 1
bytes_peer_to_backend | 6061
bytes_backend_to_peer | 4310
policy_generation     | 2
setup_latency_ms      | 113
```

The tunnel is up over HTTP/3 on the device address. Three sessions were
accepted and one peer with no policy rule was refused. `sessions_accepted`
counts connections, not logins: one of the three was then rejected by
`pg_hba.conf`. The policy was reloaded once. [Operations](docs/operations.md)
describes every column.

## How it works

The helper joins the gVPC through Datum Connect and runs a userspace TCP/IP
stack on the device's IPv6 address. When a peer opens a connection, the helper
checks the peer's source address against the policy file before it answers.
For an admitted peer, it connects to PostgreSQL on loopback from the source
address that the policy names.

Admission and login are separate checks. PostgreSQL still does TLS, login and
permissions. See [architecture](docs/architecture.md).

## Documentation

| Guide | What it covers |
| --- | --- |
| [Installation](docs/install.md) | Build, install, enable, check readiness, uninstall |
| [First connection](docs/first-connection.md) | From a Datum project to a working `psql`, from a workload or another machine |
| [Configuration](docs/configuration.md) | Every setting, `register`, and what happens when the helper or a peer goes away |
| [Authentication](docs/authentication.md) | `pg_hba.conf` per peer, SCRAM, and Datum identity login (lab only) |
| [Operations](docs/operations.md) | Readiness, statistics, exit codes, policy reload, key rotation, revocation |
| [Architecture](docs/architecture.md) | Processes, data path, credentials and trust boundaries |

The [documentation index](docs/README.md) lists everything, including the
helper contract and the [research notes](docs/research/README.md).

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md) and the [test guide](test/README.md).

## License

[Unlicense](LICENSE), with these exceptions, which keep their own terms:

- `helper/internal/netstack/tun.go` is adapted from wireguard-go (MIT,
  [`LICENSE.wireguard-go`](helper/internal/netstack/LICENSE.wireguard-go)).
- `helper/patches/` changes connect-go's test provider (Apache-2.0); it is
  applied to test builds only.
- The Datum and PostgreSQL marks in the header art belong to their owners
  ([artwork sources](docs/assets/README.md)).

The Go modules the helper uses keep their licenses (Apache-2.0, MIT and
BSD-3-Clause). Release tarballs carry their texts in `THIRD_PARTY_LICENSES`.
