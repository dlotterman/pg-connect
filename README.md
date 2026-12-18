![Datum plus PostgreSQL](docs/assets/header.svg)

# pg-connect

pg-connect connects a PostgreSQL server to a private Datum network, with no
sidecar to run.

**[Documentation](docs/README.md)** · **[Run it in a container](docs/container.md)** · **[Changelog](CHANGELOG.md)**

## Overview

pg-connect is a PostgreSQL extension that makes your database server a device on
a [Datum](https://www.datum.net/) [Galactic VPC (gVPC)](https://www.datum.net/docs/galactic-vpc/overview),
a private IPv6 network. [Datum Compute](https://www.datum.net/docs/compute/overview)
workloads and other devices on the network reach the database at a private
address, using the PostgreSQL clients they already have. The database needs no
public address and no inbound firewall rule.

pg-connect is built on [connect-go](https://github.com/datum-cloud/connect-go),
Datum's open source Go SDK for Datum Connect. To Datum, your database is a
Connector, like any other device that joins a gVPC from outside the platform. See
[Where pg-connect fits](#where-pg-connect-fits).

- **Managed by PostgreSQL.** A background worker starts, monitors, and stops the
  tunnel with the server. There is no separate service to deploy.
- **Set up from SQL.** The device key, the gateway, and the admitted peers live in
  the database. After you preload the library, setup and changes need no file on
  the server and no restart.
- **Unprivileged.** The tunnel and its TCP/IP stack run in userspace, as the
  PostgreSQL OS user. They need no root access, TUN device, or kernel routes.
- **Access control by network address.** You admit source prefixes with
  `pg_connect_allow()`, and each one gets a loopback address that `pg_hba.conf`
  can match.
- **Standard PostgreSQL security.** TLS runs end to end between the client and
  PostgreSQL, which still handles login and permissions. pg-connect refuses
  sessions that don't start TLS.
- **Observable from SQL.** SQL functions report readiness, tunnel health, and
  traffic.

```mermaid
flowchart LR
  wl["Datum Compute workload"] --> gvpc(("gVPC"))
  dev["Joined device"] --> gvpc
  gvpc <-->|"Datum Connect (MASQUE)"| helper["pg-connect helper"]
  subgraph server["Database server"]
    helper <-->|"loopback source from policy"| db[("PostgreSQL")]
  end
```

## Where pg-connect fits

pg-connect is one client in the Datum Connect ecosystem. It relies on the
following parts:

| Part | Role |
| --- | --- |
| [Galactic VPC](https://www.datum.net/docs/galactic-vpc/overview) | The private network that the database joins |
| [Galactic](https://www.datum.net/docs/platform/galactic) | The open source network that Datum runs gVPCs on. You don't install it. |
| [Connectors](https://www.datum.net/docs/connectors/overview) | How Datum represents something outside the platform that connects in. `register` creates one for your database. |
| [Datum Connect](https://github.com/datum-cloud/connect) | Brings devices onto a gVPC through a managed gateway. Its `connectd` daemon joins a whole machine. |
| [connect-go](https://github.com/datum-cloud/connect-go) | The Go SDK that opens the tunnel and keeps it connected. `connectd` uses it too. |

On top of connect-go, pg-connect adds what a database needs: a userspace TCP/IP
stack, device key handling, a policy that admits peers, a mapping to
`pg_hba.conf`, and supervision by PostgreSQL. To put a whole machine on the
network instead of only PostgreSQL, use `connectd`.

Datum Connect and connect-go are in preview, so their interfaces can change. To
join a database to a gVPC, follow [First connection](docs/first-connection.md).

## Project status

pg-connect is experimental and isn't ready for production use. It has no
high-availability support.

| Area | Tested with |
| --- | --- |
| Extension and worker | PostgreSQL 15 to 19 on Linux amd64 |
| SQL setup | PostgreSQL 15 to 19 with a test helper, and the full path on PostgreSQL 18 with a local test provider. Against Datum Connect on PostgreSQL 18 on 2026-12-18, including the TLS check, `pg_connect.autostart`, and key rotation |
| Release tarball on a cloud VM | PostgreSQL 18 on Debian 12 with no public address, set up with SQL, with Compute clients in three regions, against Datum Connect on 2026-12-18 |
| Full path over Datum Connect | PostgreSQL 18 on Linux, with a setup in `postgresql.conf`, against the production service on 2026-12-16 |
| Container image | Builds and starts on PostgreSQL 15 to 19; full path on PostgreSQL 18 and 19 with a local test provider |
| FreeBSD and Alpine Linux | FreeBSD 15.2 and Alpine 3.23 (musl) on amd64 with PostgreSQL 18: build, regression test, and the full path with a local test provider. Not yet against Datum Connect. See [the results](docs/research/platforms.md) |
| Login with a Datum identity (OAuth) | PostgreSQL 18, for labs only until Datum offers a [per-database audience](docs/authentication.md#datum-identity-login-with-oauth-postgresql-18-lab-only) |

## Quick start

These steps install pg-connect on an existing PostgreSQL 18 server and set it up
with SQL. To start from the official PostgreSQL container image instead, see
[Run in a container](docs/container.md).

### Before you begin

You need the following:

- PostgreSQL 15 or later with its server headers, and [TLS turned on](docs/first-connection.md#4-give-postgresql-a-tls-certificate).
- A C compiler, Make, and Go 1.27.4 or later.
- A Datum project with Connect enabled, and a
  [Connect gateway](docs/first-connection.md#1-what-you-need-in-datum) for its network.
- A [Datum credential](docs/configuration.md#datum-credentials) for the project: a
  service account file or an access token. Only registration uses it, and it can
  stay on your workstation.

For the full list, see [Installation](docs/install.md#prerequisites).

### 1. Build and install

On Linux amd64, you can [install a release tarball](docs/releases.md#install-from-a-tarball)
instead of building. To build from source, run the following:

```sh
make PG_CONFIG=/usr/lib/postgresql/18/bin/pg_config with_llvm=no
sudo make PG_CONFIG=/usr/lib/postgresql/18/bin/pg_config with_llvm=no install
```

### 2. Preload the library

Add this line to `postgresql.conf`, appending to any existing list, and restart
PostgreSQL:

```conf
shared_preload_libraries = 'pg_connect'
```

The rest of the setup is SQL.

### 3. Create the device key

As a superuser, run the following in the `postgres` database:

```sql
CREATE EXTENSION pg_connect;
SELECT pg_connect_public_key();
```

The private key stays in the database, and only a superuser can read it.

### 4. Register the database

On any Linux machine with the helper and your Datum credential, register the public
key. In this example, `datum.json` is a service account file with mode 0600:

```sh
pg-connect-helper register --project my-project --name db1 \
    --credentials-file "$HOME/datum.json" \
    --public-key PUBLIC_KEY --dns-name db1
```

The command creates the device in Datum, publishes `db1.datum.internal` in the
network's private DNS, and prints a `pg_connect_configure()` statement. Its last line
on stderr gives the device's address and the network's routes.

With `datumctl` instead, you can
[register from SQL](docs/configuration.md#register-from-sql).

### 5. Admit peers

Run the statement that `register` printed. Then admit the network's prefix, which
is the first route that `register` printed:

```sql
SELECT pg_connect_configure(authority => 'GATEWAY', vpc => 'NAMESPACE/NETWORK');
SELECT pg_connect_allow('fd12:3456:789a::/48');   -- returns 127.0.1.17
```

Note the address that `pg_connect_allow()` returns. Sessions from those peers come
from that loopback address. Peers that match the same prefix share one
`pg_hba.conf` identity and one limit of 8 sessions (`max_connections_per_peer`).
After you know your peers' addresses,
[narrow the prefixes](docs/first-connection.md#5-admit-peers).

### 6. Allow the peers in pg_hba.conf

Before you start the tunnel, decide which logins the peers get. Otherwise, the
server's existing rules for loopback addresses apply to them. If you can edit
`pg_hba.conf`, give the address its own rule, before any broader one:

```conf
hostssl all all 127.0.1.17/32 scram-sha-256
host    all all 127.0.1.0/24  reject
```

Then reload the configuration:

```sql
SELECT pg_reload_conf();
```

### 7. Start the tunnel and check it

Start the tunnel, and check that it's up:

```sql
SELECT pg_connect_start();
SELECT * FROM pg_connect_status();
SELECT coalesce(pg_connect_ready() AND NOT stale AND listener_bound
                AND state IN ('up', 'fallback'), false) AS tunnel_healthy
FROM pg_connect_stats();
```

When `tunnel_healthy` is `t`, the database is on the network. If it stays `f`,
the `detail` column of `pg_connect_status()` says why; see
[Troubleshooting](docs/first-connection.md#10-troubleshooting).

### 8. Connect

From a workload on the same network, use any PostgreSQL client:

```sh
psql "host=db1.datum.internal dbname=app user=app sslmode=verify-full sslrootcert=ca.crt"
```

The server certificate must name `db1.datum.internal`.
[First connection](docs/first-connection.md) covers certificates, a complete
Compute workload, and connecting from another machine.

## Monitor from SQL

`pg_connect_stats()` returns one row that describes the running helper. This
abridged sample is from the local end-to-end test on PostgreSQL 18:

```text
-[ RECORD 1 ]---------+------------------------------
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
setup_latency_ms      | 113
```

The tunnel is up over HTTP/3. The helper accepted three connections and refused
one peer that matched no policy rule. [Operations](docs/operations.md#check-the-server)
describes every column.

## How it works

The worker launches a helper process, which uses connect-go to open a tunnel to a
Connect gateway. The tunnel carries IP packets over HTTP/3 or HTTP/2 (MASQUE
CONNECT-IP, [RFC 9484](https://datatracker.ietf.org/doc/rfc9484/)). The helper
runs a userspace TCP/IP stack on the device's IPv6 address. When a peer
connects, the helper checks its source address against the admitted prefixes before
it answers. For an admitted peer, the helper opens a loopback connection to
PostgreSQL from the prefix's loopback address, and checks that the session starts
TLS.

Admission and login are separate checks: the helper decides who can reach
PostgreSQL, and PostgreSQL decides who can log in.
[Architecture](docs/architecture.md) describes the design and its trust
boundaries.

## Documentation

| Guide | Contents |
| --- | --- |
| [Installation](docs/install.md) | Build, install, upgrade, and uninstall |
| [Run in a container](docs/container.md) | Build an image from the official PostgreSQL image, and run it |
| [First connection](docs/first-connection.md) | Go from a Datum project to a working `psql` session |
| [Configuration](docs/configuration.md) | The SQL functions, every setting, and every `register` option |
| [Authentication](docs/authentication.md) | Set login rules for each peer, with SCRAM or a Datum identity |
| [Operations](docs/operations.md) | Monitor, change the admitted peers, rotate keys, and cut off a peer |
| [Architecture](docs/architecture.md) | Processes, data path, credentials, and trust boundaries |

The [documentation index](docs/README.md) also lists the helper contract and the
research notes.

### Learn more about Datum

- [Meet me in the Galactic VPC](https://www.datum.net/blog/galactic-vpc-backbone):
  what a gVPC is, and the ways to connect to one.
- [It's not magic, it's just IPv6](https://www.datum.net/blog/ipv6-datum-compute):
  how Datum assigns the addresses that you admit with `pg_connect_allow()`.
- [gVPC addressing](https://www.datum.net/docs/galactic-vpc/networks/addressing)
  and [private DNS](https://www.datum.net/docs/domain-dns/private-dns): reference
  for network prefixes and `datum.internal` names.

## Contributing

Contributions are welcome. Start with [CONTRIBUTING.md](CONTRIBUTING.md) and the
[test guide](test/README.md).

## License

pg-connect is released under the [Unlicense](LICENSE). The following parts keep
their own terms:

- `helper/internal/netstack/tun.go` is adapted from wireguard-go (MIT,
  [`LICENSE.wireguard-go`](helper/internal/netstack/LICENSE.wireguard-go)).
- `helper/patches/` modifies connect-go's test provider (Apache-2.0) and applies
  to test builds only.
- The Datum and PostgreSQL marks in the header art belong to their owners
  ([artwork sources](docs/assets/README.md)).

The Go modules that the helper links keep their own licenses (Apache-2.0, MIT, and
BSD-3-Clause). Release tarballs and container images include the license texts in
`THIRD_PARTY_LICENSES`.
