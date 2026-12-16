# Installation

[Documentation](README.md) · [Project overview](../README.md)

This guide builds pg-connect from source, installs it into a PostgreSQL
server, enables the worker and checks that it is ready. To get the Datum side
working too, follow [first connection](first-connection.md).

## Prerequisites

On the build machine:

- PostgreSQL 15 or newer, with its server headers and PGXS (for example
  Debian's `postgresql-server-dev-18`).
- A C compiler and Make.
- Go 1.27.4 or newer, for the helper. The first build downloads its Go modules.
- For PostgreSQL 18 or newer: the Kerberos headers (`libkrb5-dev` or
  `krb5-devel`). The OAuth validator module needs them. `PG_OAUTH=no` skips
  that module.

On the database server:

- Linux. The helper connects to PostgreSQL from `127.0.1.x` source addresses,
  which Linux routes to loopback without any setup. Other platforms are not
  tested.
- A system CA bundle (for example the `ca-certificates` package). The helper
  checks the Connect gateway's public TLS certificate against it.
- Outbound UDP 443 (HTTP/3) or TCP 443 (HTTP/2) to the Connect gateway. The
  tests reached the gateway directly, without an HTTP proxy.
- A Datum network with IPv6 addresses. The helper supports only IPv6 device
  addresses.

The supervisor is tested on PostgreSQL 15 to 19. The whole path is tested on
PostgreSQL 18.

## Install a release

Release tarballs for PostgreSQL 15 to 19 on Linux amd64 hold the built extension
and helper. See [releases](releases.md), then continue with
[enabling the worker](#enable-the-worker). To build from source instead, read on.

## Build and install

From the repository root, as an unprivileged user:

```sh
make PG_CONFIG=/usr/lib/postgresql/18/bin/pg_config with_llvm=no
sudo make PG_CONFIG=/usr/lib/postgresql/18/bin/pg_config with_llvm=no install
```

- Put `PG_CONFIG=...` after `make`. Leave it out when `pg_config` on your
  `PATH` belongs to the right PostgreSQL.
- `with_llvm=no` skips LLVM bitcode, so no LLVM toolchain is needed.
- `make` builds the extension and, when `go` is on the `PATH`, the helper
  (`helper/bin/pg-connect-helper`, a static binary). Set `GO=` to use another
  Go binary.
- `sudo` often drops Go from the `PATH`. `make install` then installs the
  helper the first `make` built, and says so. Check the installed helper
  before you restart PostgreSQL:
  `/usr/lib/postgresql/18/bin/pg-connect-helper --version`.

To build the extension without Go, and install a helper built elsewhere:

```sh
make PG_CONFIG=/usr/lib/postgresql/18/bin/pg_config with_llvm=no HELPER_BUILD=no
sudo make PG_CONFIG=/usr/lib/postgresql/18/bin/pg_config with_llvm=no HELPER_BUILD=no \
    HELPER=/path/to/pg-connect-helper install
```

To look at the files before a real install, stage them into an empty
directory:

```sh
make PG_CONFIG=/usr/lib/postgresql/18/bin/pg_config with_llvm=no DESTDIR=/tmp/pg-connect-stage install
```

## Where the files go

The install puts these files in the directories that `pg_config` reports:

| Directory | Files |
| --- | --- |
| `pg_config --pkglibdir` | `pg_connect.so`, and `pg_connect_oauth.so` on PostgreSQL 18+ |
| `pg_config --sharedir` + `/extension` | `pg_connect.control` and the `pg_connect--*.sql` install and upgrade scripts |
| `pg_config --bindir` | `pg-connect-helper` |

Check the installed helper version before restarting the cluster.

```sh
/usr/lib/postgresql/18/bin/pg-connect-helper --version
```

The helper must be owned by root or the PostgreSQL OS user, and not group- or
world-writable. It must have no setuid or setgid bit and no file capabilities.
`sudo make install` into the system prefix gives you that. The worker checks
it before every start.

## Upgrade from 0.1.0 or 0.1.1

Install the new files and restart the cluster so PostgreSQL loads the new
module. In each database that already has the extension, run the following
as the extension owner or a superuser.

```sql
ALTER EXTENSION pg_connect UPDATE TO '0.1.2';
SELECT extversion, pg_connect_version()
FROM pg_extension WHERE extname = 'pg_connect';
```

Both versions should be `0.1.2`. The update keeps the existing functions and
grants. The worker still uses the cluster settings in `postgresql.conf`.

## Enable the worker

Creating the extension does not start anything. The worker belongs to the
cluster and starts from `postgresql.conf`:

```mermaid
flowchart LR
  pm["PostgreSQL postmaster"] -.->|starts| worker["pg_connect supervisor"]
  worker -.->|starts and watches| helper["pg-connect-helper"]
  helper <-->|"loopback TCP"| backend["PostgreSQL backend"]
```

You need a device key, the Connect `authority` and `vpc`, and a policy file.
`pg-connect-helper register` makes the first three
([first connection](first-connection.md#2-register-the-database)). Then set:

```conf
shared_preload_libraries = 'pg_connect'   # append to any existing list
include '/etc/postgresql/pg-connect.conf' # key_file, authority, vpc from register
pg_connect.enabled = on
pg_connect.helper_path = '/usr/lib/postgresql/18/bin/pg-connect-helper'
pg_connect.policy_file = '/etc/postgresql/pg-connect.policy'
client_connection_check_interval = 1000
```

- Use your installation's `pg_config --bindir` in `helper_path`.
- `client_connection_check_interval` lets a busy backend notice that its peer
  went away. See [when a peer disappears](configuration.md#when-a-peer-disappears).
- PostgreSQL must accept TCP on `127.0.0.1:5432` (the default
  `listen_addresses = 'localhost'` does), or set `pg_connect.backend_address`.

All `pg_connect.*` settings need a server restart. A missing or invalid setting
stops the server from starting, with a message that names it.
[Configuration](configuration.md) lists every setting.

Restart PostgreSQL with your service manager, for example:

```sh
sudo systemctl restart postgresql
```

## Check readiness

As a database superuser, in a database of your choice:

```sql
CREATE EXTENSION pg_connect;
SELECT pg_connect_version();   -- 0.1.2
SELECT pg_connect_ready();     -- t once the helper serves its gVPC address
SELECT stale, state, transport, listener_bound, address FROM pg_connect_stats();
```

- `pg_connect` is not a trusted extension, so a superuser must create it. It
  only adds the SQL functions to that database.
- `pg_connect_ready()` is true once the current helper has its address and
  serves it. For current tunnel health, check that `stale` is false,
  `listener_bound` is true and `state` is `up` or `fallback`.
- Grant a monitoring role access to the two restricted functions.

```sql
GRANT EXECUTE ON FUNCTION pg_connect_ready() TO monitoring;
GRANT EXECUTE ON FUNCTION pg_connect_stats() TO monitoring;
```

If readiness stays false, look for `pg_connect lifecycle` lines in the server
log. [Operations](operations.md) explains them.

## Uninstall

1. Turn the worker off: remove `pg_connect` from `shared_preload_libraries` (or
   set `pg_connect.enabled = off`) and restart PostgreSQL.
2. In each database where you created it:

   ```sql
   DROP EXTENSION pg_connect;
   ```

   This alone does not stop the worker.
3. Remove the installed files:

   ```sh
   sudo make PG_CONFIG=/usr/lib/postgresql/18/bin/pg_config with_llvm=no uninstall
   ```

4. Remove the Connect objects that `register` made, if you no longer need the
   device:

   ```sh
   datumctl delete connectnetworkbindings.connect.datumapis.com db1 -n default --project my-project
   datumctl delete connectors.connect.datumapis.com db1 -n default --project my-project
   ```

5. Delete the key file, the policy file and the conf file you included.

`make clean` removes build output, including `helper/bin/pg-connect-helper`.

## Next steps

- [First connection](first-connection.md): register, admit a peer, connect.
- [Authentication](authentication.md): `pg_hba.conf` rules per peer.
