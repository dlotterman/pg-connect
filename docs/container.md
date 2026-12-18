# Run in a container

[Documentation](README.md) · [Project overview](../README.md)

The [Containerfile](../Containerfile) builds pg-connect into the
[official PostgreSQL image](https://hub.docker.com/_/postgres). This guide shows
you how to build the image, run the container, and set up the tunnel with SQL.

The image adds the extension, the helper, and the CA certificates that the helper
needs to verify the Connect gateway. Everything else comes from the official
image, so its environment variables, volumes, and initialization scripts work as
documented. pg-connect stays off until you turn it on. The device key lives in the
database, so the container needs no key file.

The container needs no added capabilities, no TUN device, and no published port.
It needs outbound access to the Connect gateway on UDP 443 (HTTP/3) or TCP 443
(HTTP/2).

## Before you begin

You need the following:

- A Linux host with Podman or Docker. The examples use `podman`. For Docker,
  replace `podman` with `docker`.
- A Datum project with Connect enabled, and a
  [Datum credential](configuration.md#datum-credentials) for it on the host. See [What you need in Datum](first-connection.md#1-what-you-need-in-datum).
- A copy of this repository.

The commands use PostgreSQL 18 and the placeholder names from
[First connection](first-connection.md). Replace `my-project`, `db1`, and
`fd12:3456:789a::/48` with your own values.

## 1. Build the image

From the repository root, build the image:

```sh
podman build -f Containerfile -t pg-connect:18 .
```

To build for another major version from 15 to 19, set `PG_MAJOR`:

```sh
podman build -f Containerfile --build-arg PG_MAJOR=17 -t pg-connect:17 .
```

The image is based on the Debian variant of the official image. The Alpine
variant isn't supported.

## 2. Prepare the configuration

Create a directory for the server's files:

```sh
mkdir -m 700 db1-config
```

Add the following files to it:

1. Add `server.crt` and `server.key`, a TLS certificate for `db1.datum.internal`
   and its private key. To create them for a lab, run the `openssl` commands in
   [Give PostgreSQL a TLS certificate](first-connection.md#4-give-postgresql-a-tls-certificate)
   in a separate directory on the host, and copy only these two files to
   `db1-config`. The CA's private key doesn't belong on the server.

2. Create `pg_hba.conf`, which accepts `psql` inside the container and TLS
   connections from the tunnel, and rejects everything else. The first prefix
   you admit gets `127.0.1.17`:

   ```conf
   local   all all                trust
   hostssl all all 127.0.1.17/32  scram-sha-256
   host    all all all            reject
   ```

3. Create `server.conf`, which preloads pg-connect and turns on TLS:

   ```conf
   shared_preload_libraries = 'pg_connect'
   client_connection_check_interval = 1000
   ssl = on
   ssl_cert_file = '/etc/pg-connect/server.crt'
   ssl_key_file = '/etc/pg-connect/server.key'
   hba_file = '/etc/pg-connect/pg_hba.conf'
   ```

Copy the files into a volume, owned by the container's `postgres` user:

```sh
podman run --rm -v db1-config:/etc/pg-connect -v "$PWD/db1-config:/source:ro" pg-connect:18 \
    sh -c 'install -o postgres -g postgres -m 0600 /source/* /etc/pg-connect/'
```

PostgreSQL refuses a private key that belongs to another user, so the copy sets the
owner. On hosts that enforce SELinux, use `:ro,Z` instead of `:ro`.

## 3. Start the server

1. Set a password for the `postgres` role, and start the container:

   ```sh
   read -rs POSTGRES_PASSWORD && export POSTGRES_PASSWORD
   podman run -d --name db1 -e POSTGRES_PASSWORD \
       -v db1-data:/var/lib/postgresql \
       -v db1-config:/etc/pg-connect \
       pg-connect:18
   ```

   For PostgreSQL 17 and earlier, mount the data volume at
   `/var/lib/postgresql/data`.

2. Wait until the server accepts connections:

   ```sh
   until podman exec db1 pg_isready -q -h 127.0.0.1; do sleep 1; done
   ```

3. Include `server.conf` from the server's own configuration, and restart:

   ```sh
   echo "include '/etc/pg-connect/server.conf'" |
       podman exec -i db1 sh -c 'cat >> "$PGDATA/postgresql.conf"'
   podman restart db1
   until podman exec db1 pg_isready -q -h 127.0.0.1; do sleep 1; done
   ```

   The line is stored in the data volume, so you add it only once. These steps
   also work for an existing data volume from the official image. This is the
   last restart; the rest is SQL.

## 4. Create the key and register the database

1. Create the extension and the device key, and keep the public key:

   ```sh
   podman exec db1 psql -U postgres -c 'CREATE EXTENSION pg_connect'
   PUBLIC_KEY=$(podman exec db1 psql -U postgres -Atc 'SELECT pg_connect_public_key()')
   ```

2. Copy the helper out of the image. `register` runs on the host, so that the
   Datum credential never enters the container:

   ```sh
   podman run --rm pg-connect:18 cat /usr/lib/postgresql/18/bin/pg-connect-helper > pg-connect-helper
   chmod +x pg-connect-helper
   ```

3. Register the public key, save the statement that `register` prints, and run
   it only if registration succeeds. In this example, `datum.json` is a service
   account file with mode 0600:

   ```sh
   ./pg-connect-helper register --project my-project --name db1 \
       --credentials-file "$HOME/datum.json" \
       --public-key "$PUBLIC_KEY" --dns-name db1 > db1-settings.sql &&
       podman exec -i db1 psql -U postgres -v ON_ERROR_STOP=1 < db1-settings.sql
   ```

   `db1-settings.sql` holds no secrets.

   If the network has no Connect gateway, add
   `--gateway connect-gw --create-gateway --timeout 15m`.

   The last line on stderr gives the device's address and the network's routes.
   The first route is the network's prefix, which you use in the next step.

## 5. Admit peers and start the tunnel

Admit every peer on the network, and start the tunnel:

```sh
podman exec db1 psql -U postgres -c "SELECT pg_connect_allow('fd12:3456:789a::/48')"
podman exec db1 psql -U postgres -c 'SELECT pg_connect_start()'
```

`pg_connect_allow()` returns `127.0.1.17`, the address in `pg_hba.conf`. Then check
the tunnel:

```sh
podman exec db1 psql -U postgres -c 'SELECT * FROM pg_connect_status()'
podman exec db1 psql -U postgres -xc 'SELECT state, transport, address FROM pg_connect_stats()'
```

When the tunnel is up, the status is `ready`, `state` is `up` or `fallback`, and
`address` is the address that `register` printed. Otherwise, the `detail` column
says why. Also look for `pg_connect lifecycle` in `podman logs db1`, and see
[Troubleshooting](first-connection.md#10-troubleshooting).

To create a login for your application and connect to the database, continue with
[Allow the peers in pg_hba.conf](first-connection.md#6-allow-the-peers-in-pg_hbaconf)
and [Connect from a Compute workload](first-connection.md#8-connect-from-a-compute-workload).
The `pg_hba.conf` file from step 2 already allows password logins through the
tunnel.

## Maintain the container

**Change the admitted peers.** Use `pg_connect_allow()` and `pg_connect_deny()`; see
[Change the admitted peers](operations.md#change-the-admitted-peers). A new prefix
gets the next loopback address, so add a `pg_hba.conf` rule for it to
`db1-config/pg_hba.conf`, repeat the copy command from
[step 2](#2-prepare-the-configuration), and run `SELECT pg_reload_conf()`.

**Update the image.** Rebuild with `--pull` to pick up the latest PostgreSQL minor
version, and replace the container. The volumes keep the data, which includes the
device key and the SQL setup, and the configuration files.

```sh
podman build --pull -f Containerfile -t pg-connect:18 .
podman stop db1 && podman rm db1
```

Run the `podman run` command from [step 3](#3-start-the-server) again. The tunnel
starts by itself. If the pg-connect version changed,
[update the extension](install.md#upgrade-from-an-earlier-version) in each database that
uses it.

**Copy the data volume.** The data volume holds the device key. A server started
from a copy doesn't start the tunnel by itself, so it can't take the session from
the original. See
[Restored copies and failover](configuration.md#restored-copies-and-failover).

**Run more than one server.** Give each server its own data volume and register it
under its own name. Two servers that share a device key take the session from each
other, and the helper that loses it stops until you intervene. See
[Exit codes](operations.md#exit-codes-and-what-the-supervisor-does).

tions.md#exit-codes-and-what-the-supervisor-does).

## What was tested

`test/container/run.sh` builds the image and follows these steps on PostgreSQL 15
to 19 with Podman on Linux amd64, up to the start of the helper. It has no network,
so it runs `pg_connect_configure()` with test values instead of `register`. On PostgreSQL 18,
`test/e2e/run.sh` runs the image against a local test provider, with client
connections through the tunnel. The image has not been run against Datum Connect
itself.
