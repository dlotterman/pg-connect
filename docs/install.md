# Installation

[Documentation](README.md) · [Project overview](../README.md)

This guide shows you how to build pg-connect from source, install it into a
PostgreSQL server, turn on the worker, and check that it's ready. To set up the
Datum side, follow [First connection](first-connection.md). To run PostgreSQL in a
container, see [Run in a container](container.md) instead.

## Prerequisites

On the build machine:

- PostgreSQL 15 or later, with its server headers and PGXS (for example,
  Debian's `postgresql-server-dev-18`).
- A C compiler and Make.
- Go 1.27.4 or later, for the helper. The first build downloads its Go modules.
- For PostgreSQL 18 or later, the Kerberos headers (`libkrb5-dev` or
  `krb5-devel`). The OAuth validator module needs them. `PG_OAUTH=no` skips
  that module.

On the database server:

- Linux. The helper connects to PostgreSQL from `127.0.1.x` source addresses,
  which Linux routes to loopback by default. Other platforms aren't tested.
- A system CA bundle (for example, the `ca-certificates` package). The helper
  checks the Connect gateway's public TLS certificate against it.
- Outbound UDP 443 (HTTP/3) or TCP 443 (HTTP/2) to the Connect gateway. The
  tests reached the gateway directly, without an HTTP proxy.
- A Datum network with IPv6 addresses. The helper supports only IPv6 device
  addresses.

The worker is tested on PostgreSQL 15 to 19. The full path over Datum Connect is
tested on PostgreSQL 18.

## Install a release

Release tarballs contain the built extension and helper for PostgreSQL 15 to 19 on
Linux amd64. Published tarballs are on the
[GitHub releases page](https://github.com/dlotterman/pg-connect/releases). To use
one, follow [Install from a tarball](releases.md#install-from-a-tarball), and then
[turn on the worker](#enable-the-worker).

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

To inspect the files before you install them, stage them in an empty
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

The helper must be owned by root or the PostgreSQL OS user, and not group- or
world-writable. It must have no setuid or setgid bit and no file capabilities.
`sudo make install` into the system prefix meets these requirements. The worker
checks them before every start.

## Upgrade from an earlier version

Install the new files and restart the cluster so PostgreSQL loads the new
module. In each database that already has the extension, run the following
as the extension owner or a superuser.

```sql
ALTER EXTENSION pg_connect UPDATE TO '0.2.0';
SELECT extversion, pg_connect_version()
FROM pg_extension WHERE extname = 'pg_connect';
```

Both versions should be `0.2.0`. The update keeps the existing functions and
grants, and adds the [SQL setup](configuration.md#set-up-with-sql) functions. A
worker set up in `postgresql.conf` keeps using those settings.

## Enable the worker

The worker belongs to the cluster and starts from `postgresql.conf`.
`CREATE EXTENSION` only adds SQL functions to a database and doesn't start the
worker.

```mermaid
flowchart LR
  pm["PostgreSQL postmaster"] -.->|starts| worker["pg_connect supervisor"]
  worker -.->|starts and watches| helper["pg-connect-helper"]
  helper <-->|"loopback TCP"| backend["PostgreSQL backend"]
```

You need a device key, the Connect `authority` and `vpc`, and a policy file.
`pg-connect-helper register` [creates the first three](first-connection.md#2-register-the-database).
Then add these settings:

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

The first start needs a server restart. Later, most settings
[change without one](configuration.md#apply-a-change). A missing or invalid setting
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
SELECT pg_connect_version();   -- 0.2.0
SELECT pg_connect_ready();     -- t once the helper serves its gVPC address
SELECT stale, state, transport, listener_bound, address FROM pg_connect_stats();
```

- `pg_connect` is not a trusted extension, so a superuser must create it. It
  only adds the SQL functions to that database.
- `pg_connect_ready()` is true once the current helper has its address and
  serves it. For current tunnel health, check that `stale` is false,
  `listener_bound` is true and `state` is `up` or `fallback`.

To let a monitoring role call the two restricted functions, grant it access:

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

4. If you no longer need the device, remove the Connect objects that `register`
   created:

   ```sh
   pg-connect-helper unregister --project my-project --name db1 \
       --credentials-file /var/lib/postgresql/datum.json
   ```

   Run this before you uninstall the helper, or from another machine that has it.

5. Delete the key file, the policy file, and the settings file that you included.

`make clean` removes build output, including `helper/bin/pg-connect-helper`.

## What's next

- [First connection](first-connection.md): register the database, admit a peer, and connect.
- [Authentication](authentication.md): write `pg_hba.conf` rules for each peer.
