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
- **Unprivileged.** The tunnel and its TCP/IP stack run in userspace, as the
  PostgreSQL OS user. They need no root access, TUN device, or kernel routes.
- **Access control by network address.** A policy file decides which source
  prefixes can connect, and maps each one to a loopback address that
  `pg_hba.conf` can match.
- **Standard PostgreSQL security.** TLS runs end to end between the client and
  PostgreSQL, which still handles login and permissions.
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
| Full path over Datum Connect | PostgreSQL 18 on Linux, against the production service on 2026-12-16 |
| Container image | Builds and starts on PostgreSQL 15 to 19; full path on PostgreSQL 18 and 19 with a local test provider |
| Login with a Datum identity (OAuth) | PostgreSQL 18, for labs only until Datum offers a [per-database audience](docs/authentication.md#datum-identity-login-with-oauth-postgresql-18-lab-only) |

## Quick start

These steps install pg-connect on an existing PostgreSQL 18 server. To start from
the official PostgreSQL container image instead, see
[Run in a container](docs/container.md).

### Before you begin

You need the following:

- PostgreSQL 15 or later with its server headers, and [TLS turned on](docs/first-connection.md#3-give-postgresql-a-tls-certificate).
- A C compiler, Make, and Go 1.27.4 or later.
- A Datum project with Connect enabled, and a
  [Connect gateway](docs/first-connection.md#1-what-you-need-in-datum) for its network.
- A [Datum credential](docs/configuration.md#datum-credentials) for the project: a
  service account file or an access token. Only registration uses it.

For the full list, see [Installation](docs/install.md#prerequisites).

### 1. Build and install

On Linux amd64, you can [install a release tarball](docs/releases.md#install-from-a-tarball)
instead of building. To build from source, run the following:

```sh
make PG_CONFIG=/usr/lib/postgresql/18/bin/pg_config with_llvm=no
sudo make PG_CONFIG=/usr/lib/postgresql/18/bin/pg_config with_llvm=no install
```

### 2. Register the database

As the PostgreSQL OS user, run `register` once. In this example, `datum.json` is a
service account file with mode 0600:

```sh
/usr/lib/postgresql/18/bin/pg-connect-helper register --project my-project --name db1 \
    --credentials-file /var/lib/postgresql/datum.json \
    --key-file /var/lib/postgresql/pg-connect.key \
    --conf-out /etc/postgresql/pg-connect.conf --dns-name db1
```

The command creates the device key, writes the connection settings to
`pg-connect.conf`, and publishes `db1.datum.internal` in the network's private
DNS. It then prints the device's address and the network's routes. Delete
`datum.json` from the server afterwards, because the running database doesn't use
it. To keep the credential off the server entirely, see
[Register from another machine](docs/configuration.md#register-from-another-machine).

### 3. Admit peers

Each line of the policy file maps a source prefix to a loopback address. To admit
the whole network, use the first route that `register` printed:

```sh
echo 'fd12:3456:789a::/48 127.0.1.17' | sudo -u postgres tee /etc/postgresql/pg-connect.policy
```

In `pg_hba.conf`, before any broader rule, require TLS and a password for that
address:

```conf
hostssl all all 127.0.1.17/32 scram-sha-256
host    all all 127.0.1.0/24  reject
```

Peers that match the same policy line share one `pg_hba.conf` identity and one
limit of 8 sessions (`max_connections_per_peer`). After you know your peers'
addresses, [narrow the policy](docs/first-connection.md#4-admit-peers-in-the-policy-file).

### 4. Turn on the worker

Add these settings to `postgresql.conf`, and then restart PostgreSQL:

```conf
shared_preload_libraries = 'pg_connect'   # append to any existing list
include '/etc/postgresql/pg-connect.conf'
pg_connect.enabled = on
pg_connect.helper_path = '/usr/lib/postgresql/18/bin/pg-connect-helper'
pg_connect.policy_file = '/etc/postgresql/pg-connect.policy'
```

### 5. Check the tunnel

The worker starts from `postgresql.conf`. The extension adds the SQL functions
that report on it. As a superuser, create the extension in the database that you
use for monitoring:

```sql
CREATE EXTENSION pg_connect;
SELECT coalesce(pg_connect_ready() AND NOT stale AND listener_bound
                AND state IN ('up', 'fallback'), false) AS tunnel_healthy
FROM pg_connect_stats();
```

When `tunnel_healthy` is `t`, the database is on the network. If it stays `f`,
see [Troubleshooting](docs/first-connection.md#9-troubleshooting).

### 6. Connect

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
connects, the helper checks its source address against the policy before it
answers. For an admitted peer, the helper opens a loopback connection to
PostgreSQL from the address that the policy names.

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
| [Configuration](docs/configuration.md) | Every setting and `register` option |
| [Authentication](docs/authentication.md) | Set login rules for each peer, with SCRAM or a Datum identity |
| [Operations](docs/operations.md) | Monitor, change the policy, rotate keys, and cut off a peer |
| [Architecture](docs/architecture.md) | Processes, data path, credentials, and trust boundaries |

The [documentation index](docs/README.md) also lists the helper contract and the
research notes.

### Learn more about Datum

- [Meet me in the Galactic VPC](https://www.datum.net/blog/galactic-vpc-backbone):
  what a gVPC is, and the ways to connect to one.
- [It's not magic, it's just IPv6](https://www.datum.net/blog/ipv6-datum-compute):
  how Datum assigns the addresses that you use in the policy file.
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
