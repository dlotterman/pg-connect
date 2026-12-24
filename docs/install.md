# Installation

[Documentation](README.md) · [Project overview](../README.md)

This guide shows you how to build pg-connect from source, install it into a
PostgreSQL server, and turn on the worker. To set up the tunnel and the Datum side,
follow [First connection](first-connection.md). To run PostgreSQL in a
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

- Linux or FreeBSD. The helper connects to PostgreSQL from `127.0.1.x` source
  addresses. Linux routes them to loopback by default. On FreeBSD,
  [add them to `lo0`](#add-loopback-addresses-on-freebsd). Other platforms aren't
  tested.
- A system CA bundle (for example, the `ca-certificates` package). The helper
  checks the Connect gateway's public TLS certificate against it.
- Outbound UDP 443 (HTTP/3) or TCP 443 (HTTP/2) to the Connect gateway. The
  tests reached the gateway directly, without an HTTP proxy.
- A Datum network with IPv6 addresses. The helper supports only IPv6 device
  addresses.

The worker is tested on PostgreSQL 15 to 19. The full path over Datum Connect is
tested on PostgreSQL 18. FreeBSD 15.2 and Alpine Linux 3.23 are tested on
PostgreSQL 18 with a local test provider only; see
[the results](research/platforms.md).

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

### Build on FreeBSD

Install PostgreSQL and GNU Make, and build with `gmake`:

```sh
pkg install postgresql18-server postgresql18-client gmake
gmake PG_CONFIG=/usr/local/bin/pg_config with_llvm=no HELPER_BUILD=no
gmake PG_CONFIG=/usr/local/bin/pg_config with_llvm=no HELPER_BUILD=no \
    HELPER=/path/to/pg-connect-helper install
```

The tested helper was built on Linux for FreeBSD. From the `helper` directory:

```sh
GOOS=freebsd GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -o pg-connect-helper ./cmd/pg-connect-helper
```

### Add loopback addresses on FreeBSD

FreeBSD has only `127.0.0.1` on the loopback interface. Add every source address
the helper connects from: each `source` in your policy, and each address that
`pg_connect_allow()` picks from the automatic range, which starts at
`127.0.1.17`. Without them, the helper logs `backend dial failed` with
`can't assign requested address`.

1. Add the addresses at boot. This example adds `127.0.1.17` to `127.0.1.24`;
   cover as many addresses as you have peers:

    ```sh
    sysrc ifconfig_lo0_aliases="inet 127.0.1.17-24/32"
    ```

2. Add them now:

    ```sh
    service netif restart lo0
    ```

3. Check that they're there:

    ```sh
    ifconfig lo0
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
ALTER EXTENSION pg_connect UPDATE;
SELECT extversion, pg_connect_version()
FROM pg_extension WHERE extname = 'pg_connect';
```

Both versions should be `0.3.0`. The update moves through every version in between,
keeps the existing functions and grants, and adds the new functions: the
[SQL setup](configuration.md#set-up-with-sql) in 0.2.0, and
[registration from SQL](configuration.md#register-from-sql) in 0.3.0. A
worker set up in `postgresql.conf` keeps using those settings. To move to a SQL
setup, see [Move a setup to SQL](#move-a-setup-to-sql).

## Enable the worker

The worker belongs to the cluster, so you must preload the library. Add it to
`shared_preload_libraries` in `postgresql.conf`, appending to any existing list, and
restart PostgreSQL:

```conf
shared_preload_libraries = 'pg_connect'
```

```sh
sudo systemctl restart postgresql
```

```mermaid
flowchart LR
  pm["PostgreSQL postmaster"] -.->|starts| worker["pg_connect supervisor"]
  worker -.->|starts and watches| helper["pg-connect-helper"]
  helper <-->|"loopback TCP"| backend["PostgreSQL backend"]
```

This is the only restart. The worker starts with the server and waits for a setup.
The helper defaults to `pg-connect-helper` in the directory of the `postgres`
program, where `make install` puts it; `pg_connect.helper_path` names another one.
PostgreSQL must accept TCP on `127.0.0.1:5432` (the default
`listen_addresses = 'localhost'` does), or set `pg_connect.backend_address`.

## Check the worker

As a database superuser, run the following in the `postgres` database:

```sql
CREATE EXTENSION pg_connect;
SELECT pg_connect_version();         -- 0.3.0
SELECT * FROM pg_connect_status();   -- sql | not_configured | ...
```

Keep the following in mind:

- `pg_connect` is not a trusted extension, so a superuser must create it.
- The worker reads a SQL setup from the database that `pg_connect.database` names,
  `postgres` by default. In other databases, the extension only adds the status
  functions.
- `not_configured` means that the worker runs and waits for the setup. Right after
  `CREATE EXTENSION`, the status can say `not_installed` for a moment.
  [First connection](first-connection.md#2-turn-on-the-worker-and-create-the-key)
  continues from here.

## Check readiness

After you set up and start the tunnel, check readiness:

```sql
SELECT pg_connect_ready();     -- t once the helper serves its gVPC address
SELECT stale, state, transport, listener_bound, address FROM pg_connect_stats();
```

`pg_connect_ready()` is true once the current helper has its address and serves it.
For current tunnel health, check that `stale` is false, `listener_bound` is true, and
`state` is `up` or `fallback`.

To let a monitoring role call the restricted functions, grant it access:

```sql
GRANT EXECUTE ON FUNCTION pg_connect_ready() TO monitoring;
GRANT EXECUTE ON FUNCTION pg_connect_stats() TO monitoring;
GRANT EXECUTE ON FUNCTION pg_connect_resources() TO monitoring;
GRANT EXECUTE ON FUNCTION pg_connect_status() TO monitoring;
```

If readiness stays false, check `pg_connect_status()`, and look for
`pg_connect lifecycle` lines in the server log. [Operations](operations.md)
explains them.

## Move a setup to SQL

A worker set up in `postgresql.conf` keeps that setup until you remove the tunnel
settings. The SQL setup makes its own key, so Datum sees it as a new device with a
new address. The move is staged: you prepare the SQL setup while the old tunnel
runs, and then plan a short interruption for the server restart and for clients to
reach the new address.

1. In the database that `pg_connect.database` names, create or
   [update](#upgrade-from-an-earlier-version) the extension, and get the new
   public key:

   ```sql
   SELECT pg_connect_public_key();
   ```

2. Register the public key under a new name, without `--dns-name`, and run the
   statement that `register` prints:

   ```sh
   pg-connect-helper register --project my-project --name db1-sql \
       --credentials-file "$HOME/datum.json" --public-key PUBLIC_KEY
   ```

3. Admit each line of the policy file with the same loopback address, so that
   `pg_hba.conf` keeps working, and start:

   ```sql
   SELECT pg_connect_allow('fd12:3456:789a::/48', '127.0.1.17');
   SELECT pg_connect_start();
   ```

   While the tunnel settings are in `postgresql.conf`, the worker ignores these
   rows.
4. At the planned time, remove `authority`, `vpc`, `key_file`, `grant_file`, and
   `policy_file` from `postgresql.conf`, including the file that `register` wrote,
   and restart PostgreSQL. The tunnel's sessions end. Check that
   `pg_connect_status()` returns `sql` and `ready`, and that `address` in
   `pg_connect_stats()` is the new device's address.
5. Move the clients to the new address. If they use a DNS name, remove the old
   device first, because its record still holds the name. Then register the new
   device again with the name:

   ```sh
   pg-connect-helper unregister --project my-project --name db1 \
       --credentials-file "$HOME/datum.json"
   pg-connect-helper register --project my-project --name db1-sql \
       --credentials-file "$HOME/datum.json" --public-key PUBLIC_KEY --dns-name db1
   ```

   Clients that use the name can't reach the database between the two commands,
   and they can keep the old address for up to 30 seconds, the record's TTL.
   Clients that use `hostaddr` need the new address instead.
6. When the clients work, unregister the old device if you haven't yet, and delete
   the old key file and the policy file.

To roll back before step 6, put the settings back in `postgresql.conf` and restart
PostgreSQL. The old device and its key work again as long as they still exist. If
you already removed the old device in step 5, register its key again with
`register --key-file`.

This sequence hasn't been tested as a whole.

## Uninstall

1. In the database that `pg_connect.database` names, drop the extension. In a SQL
   setup, this stops the tunnel and deletes the device key:

   ```sql
   DROP EXTENSION pg_connect;
   ```

   Drop it in the other databases where you created it too. In a setup in
   `postgresql.conf`, dropping the extension doesn't stop the worker.
2. Remove `pg_connect` from `shared_preload_libraries`, and restart PostgreSQL.
   Don't use `pg_connect.enabled = off` here: with that setting, PostgreSQL still
   loads the library, and it doesn't start after you remove the files in step 4.
3. If you no longer need the device, remove the Connect objects that `register`
   created. Run this before you remove the files, or from another machine that
   has the helper:

   ```sh
   pg-connect-helper unregister --project my-project --name db1 \
       --credentials-file "$HOME/datum.json"
   ```

4. Remove the installed files:

   ```sh
   sudo make PG_CONFIG=/usr/lib/postgresql/18/bin/pg_config with_llvm=no uninstall
   ```

5. In a setup in `postgresql.conf`, delete the key file, the policy file, and the
   settings file that you included.

`make clean` removes build output, including `helper/bin/pg-connect-helper`.

## What's next

- [First connection](first-connection.md): create the key, register the database, admit a peer, and connect.
- [Authentication](authentication.md): write `pg_hba.conf` rules for each peer.
