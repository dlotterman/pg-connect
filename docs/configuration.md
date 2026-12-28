# Configuration

[Documentation](README.md) · [Project overview](../README.md)

This page is the reference for setting up pg-connect: the SQL functions, the
`register` command, and the `pg_connect.*` settings.

The worker belongs to the cluster, so you must preload the library. That is the only
required line in `postgresql.conf`. If `shared_preload_libraries` already has a list,
append `pg_connect` to it:

```conf
shared_preload_libraries = 'pg_connect'
```

Then set up the tunnel in one of two ways:

- **A SQL setup** (recommended). The gateway, the device key, and the peers
  live in the extension's tables, and change without a restart or a file on the
  server. See [Set up with SQL](#set-up-with-sql).
- **A setup in `postgresql.conf`**, if you set any of `authority`, `vpc`,
  `key_file`, `grant_file`, or `policy_file`. The worker then ignores the tables. See
  [Set up in postgresql.conf](#set-up-in-postgresqlconf).

## Set up with SQL

Leave the tunnel settings out of `postgresql.conf`. As a superuser, or a role you
[granted the functions](#let-another-role-run-the-tunnel), run the following statements in the database that `pg_connect.database` names, `postgres` by default.
The worker doesn't stay connected to that database: a short-lived worker reads the
setup after each change. You can drop the database or copy it as a template. If
it's missing, `pg_connect_status()` says so and the tunnel stays stopped.

```sql
CREATE EXTENSION pg_connect;
SELECT pg_connect_public_key();      -- register this key with Datum Connect
-- Registration gives the gateway and the network; see Register the database:
SELECT pg_connect_configure(authority => 'gateway.example:443', vpc => 'my-namespace/my-vpc');
SELECT pg_connect_allow('fd12:3456:789a::/48');   -- returns 127.0.1.17
SELECT pg_connect_start();
SELECT * FROM pg_connect_status();
```

On FreeBSD, each address that `pg_connect_allow()` returns must be on the loopback
interface; see [Add loopback addresses on FreeBSD](install.md#add-loopback-addresses-on-freebsd).

Each change takes effect when its transaction commits. Rolling back to a savepoint
undoes the changes made after it. You can't run `PREPARE TRANSACTION` in a
transaction that changed the setup, including one that ran
`DROP EXTENSION pg_connect`.

| Function | What it does |
| --- | --- |
| `pg_connect_public_key()` | Returns the device's public key, and creates the key the first time. |
| `pg_connect_registration(name, gateway [, network] [, namespace] [, public_key])` | Returns the Datum objects that register the device, for `datumctl apply`. See [Register from SQL](#register-from-sql). |
| `pg_connect_configure([authority] [, vpc] [, require_tls])` | Sets the gateway, and whether peers must use TLS. An argument left out or `NULL` keeps its value; the first call needs `authority` and `vpc`. A new gateway starts a new helper; `require_tls` is live. Only a superuser can turn the TLS check off. See [Require TLS](#require-tls). |
| `pg_connect_configure_from(binding)` | Sets the gateway from a Ready `ConnectNetworkBinding`, and returns the device's address. See [Register from SQL](#register-from-sql). |
| `pg_connect_allow(prefix [, source])` | Admits peers in an IPv6 prefix and returns the loopback address their sessions come from, for `pg_hba.conf`. Without `source`, it picks an address from `127.0.1.17` upward that was never handed out before, so a new peer can't match a `pg_hba.conf` rule left over for a denied one. To reuse an address on purpose, a superuser passes it as `source`. Live. |
| `pg_connect_deny(prefix)` | Removes a prefix and resets its sessions. Live. |
| `pg_connect_peers()` | Lists the prefixes and their addresses. |
| `pg_connect_start()`, `pg_connect_stop()` | Start or stop the tunnel. It stays started across server restarts; see [Restored copies and failover](#restored-copies-and-failover). `pg_connect_start()` also resumes a parked or held worker, on the server where it runs. |
| `pg_connect_rotate_key([apply])` | Creates a new key and returns its public key. Register it, then call `pg_connect_rotate_key(true)` to switch; that starts a new helper. |

The other settings, such as `ca_file`, `http`, and the limits, still come from
`postgresql.conf`.

The table `pgconnect.settings` holds the device key. Only a superuser can read it:
`pg_read_all_data` doesn't grant access, and no function returns it. Logical replication
doesn't carry it and `pg_dump` doesn't dump it, so a restored dump needs a new key.
Physical backups and replicas hold it, like the rest of the data directory.
`DROP EXTENSION pg_connect` stops the tunnel and deletes the key.

### Let another role run the tunnel

The functions are revoked from `PUBLIC`. To let a role that isn't a superuser run the
tunnel, grant it the functions. The role doesn't get access to the tables, and can't
read the private key:

```sql
CREATE ROLE tunnel_admin NOLOGIN;
GRANT EXECUTE ON FUNCTION
    pg_connect_public_key(), pg_connect_registration(text, text, text, text, text),
    pg_connect_configure(text, text, boolean), pg_connect_configure_from(jsonb),
    pg_connect_allow(cidr, inet), pg_connect_deny(cidr), pg_connect_peers(),
    pg_connect_start(), pg_connect_stop(), pg_connect_rotate_key(boolean),
    pg_connect_status(), pg_connect_ready(), pg_connect_stats(), pg_connect_resources()
  TO tunnel_admin;
GRANT tunnel_admin TO alice;
```

Two choices stay with a superuser, because they decide who can log in:

- **The source address.** `pg_connect_allow()` with `source` could map peers to an
  address that `pg_hba.conf` trusts. Other roles get the next unused address from
  `127.0.1.17` to `127.0.255.254`, the automatic range.
- **Turning the TLS check off.** Other roles can turn it on.

A role that can run `pg_connect_allow()` can admit peers to every `pg_hba.conf` rule
that matches an address in the automatic range: the databases, users, login methods
and certificate checks those rules allow. Before you grant it:

1. Read the `pg_hba.conf` rules that match `127.0.1.17` to `127.0.255.254`, including
   wider ones such as `127.0.0.0/8`, and `all` rules.
2. Give the whole range one rule, the one any peer may get, with no `trust`. For
   example, `hostssl all all 127.0.0.0/16 scram-sha-256` after the rules for
   `127.0.0.1`. A rule for `127.0.1.0/24` covers only the first 239 peers; later ones
   get `127.0.2.x` and up.
3. Map peers that need other rules, such as a replication client, to an address
   outside the range. Only a superuser can do this, with `source`.

Changing the gateway and admitting peers are separate powers. To let a role keep the
tunnel running without choosing who reaches PostgreSQL, grant it
`pg_connect_configure_from()`, `pg_connect_configure()`, `pg_connect_start()`,
`pg_connect_stop()` and `pg_connect_rotate_key()`, but not `pg_connect_allow()` or
`pg_connect_deny()`. A role with the gateway functions can make the server send
traffic to any host.

For monitoring, `pg_connect_status()`, `pg_connect_ready()`, `pg_connect_stats()`
and `pg_connect_resources()` are enough.

### Require TLS

A SQL setup refuses every peer whose session doesn't start with TLS. The tunnel
ends at the Connect gateway, so a session without TLS would pass the gateway in clear
text. A general `host` rule in `pg_hba.conf` doesn't require TLS, so the helper checks.

The check affects clients as follows:

- Clients connect with `sslmode=require` or stronger, as for any server with TLS.
  Use `sslmode=verify-full` where the certificate and the name allow it: the
  helper only checks that a session starts TLS, and the client checks the
  certificate. `sslmode=prefer`, the libpq default, also works when the server
  has `ssl = on`.
- Without TLS, the client gets `FATAL: pg-connect accepts only encrypted
  connections`. The server log says `refused` with the peer's address.
- If the server has `ssl = off`, every client gets `server sent an error response
  during SSL exchange`, and the server log says to turn on `ssl`.
- A client with `sslmode=disable` sends its user name and database name before the
  refusal, in clear text. Set clients to use TLS.
- The helper tells a client that prefers GSSAPI encryption that it isn't available,
  and the client asks for TLS next. `gssencmode=require` fails.
- A query cancel request without TLS passes: it holds only a process ID and a key.

Turning the check back on closes the sessions that started while it was off.

To turn the check off, for example to use GSSAPI encryption or a `hostssl` rule
that covers every source address, run:

```sql
SELECT pg_connect_configure(require_tls => false);
```

A setup in `postgresql.conf` doesn't check: use `hostssl` rules for its sources.

### Restored copies and failover

Datum Connect gives the session to the newest client with the key, and the older
server stops. A copy restored from a backup that started the tunnel by itself would
take it from production. `pg_connect.autostart` decides where a started tunnel
starts by itself after a server start or a promotion:

| `autostart` | The tunnel starts by itself |
| --- | --- |
| `same_server` (default) | Only on the server where `pg_connect_start()` last ran |
| `always` | On any server with this data, including a promoted standby and a restored copy |
| `off` | Never; run `pg_connect_start()` after each server start, including a crash restart |

`pg_connect_start()` records the server's timeline and `pg_connect.instance`. With
`same_server`, an empty `instance` means the same timeline: a restart or a crash
keeps the tunnel, and a promotion or a point-in-time restore holds it. A set
`instance` means the same `instance` value instead. With `off`, `pg_connect_start()`
also records the server start it ran in.

The check reads what `pg_connect_start()` recorded in the setup itself. Starting one
setup never lets another start: a setup database that was saved under another name
and renamed back is held until `pg_connect_start()` runs in it.

| Event | `same_server`, no `instance` | `same_server`, with `instance` | `always` |
| --- | --- | --- | --- |
| Restart or crash | Starts | Starts | Starts |
| Failover to a standby | Held | Starts | Starts |
| Point-in-time restore | Held | Held | Starts |
| Copy of the data directory, started without recovery | **Starts** | Held | Starts |

The `instance` column assumes that a primary and its standbys share one value and
that a restored copy has another. A copy of the data directory started without
recovery stays on the same timeline, so only a different `instance` holds it. Set
`instance` where the copy can't inherit it, such as on the server command line
(`-c pg_connect.instance=...`), not in `postgresql.auto.conf` inside the data
directory.

The check also runs when you reload the configuration. If you change `instance` or
`autostart` on a running server so that the server no longer matches what
`pg_connect_start()` recorded, the tunnel stops at once and is held. To change
`instance` without an outage, run `pg_connect_start()` right after the reload.

A held tunnel has the state `held` in `pg_connect_status()`, and the server log says
why. Run `pg_connect_start()` to move the tunnel to this server. Setups in
`postgresql.conf` always start the tunnel.

## Register the database

Registration makes the database a device on a Datum network. It creates a
`Connector` for the device's public key and a `ConnectNetworkBinding` that joins it
to the network through a gateway. The binding's status then gives the gateway and
the network that `pg_connect_configure()` needs. There are two ways to register:

- [From SQL](#register-from-sql), with `datumctl` or the Datum portal on any machine.
  Use this when you can't run programs on the database server.
- [With `pg-connect-helper register`](#register-with-pg-connect-helper-register),
  which also creates a gateway and a private DNS name if you ask it to. It's the only
  way for a setup in `postgresql.conf`.

### Register from SQL

You need `datumctl`, signed in to the project, and an existing `managed-network-v1`
gateway on the network. List the gateways with `datumctl get connectgateways`.

1. Print the objects for the device, and apply them. In this example, the device
   is `db1` and the gateway is `my-gateway`:

   ```sh
   psql -XAt -d postgres -c "SELECT pg_connect_registration('db1', 'my-gateway')" \
       | datumctl apply -f - --project my-project
   ```

   `pg_connect_registration()` creates the device key on first use. The network and
   namespace default to `default`; pass `network =>` or `namespace =>` to change them.
   You can also paste the objects into the Datum portal.

2. Wait until the binding is ready. In tests this took from 6 seconds to almost 8
   minutes:

   ```sh
   datumctl get connectnetworkbindings db1 --project my-project -o json > db1-binding.json
   ```

   Repeat until `status.conditions` has `Ready` with status `True`.

3. Set up the gateway from the binding:

   ```sh
   psql -XAt -d postgres -v "binding=$(cat db1-binding.json)" \
       <<<"SELECT pg_connect_configure_from(:'binding')"
   ```

   The function returns the device's address, which clients connect to: the
   address in the binding's `status.assignedAddress`, or the first address of its
   plan's `/96` where Connect reports only the `/96` or nothing. It refuses a binding that isn't ready, whose
   status is older than its spec, whose address lies outside its `/96`, or whose
   gateway is named by an IP address instead of a host name. `register` refuses
   the same bindings.

The objects carry the label `app.kubernetes.io/managed-by: pg-connect`, so
[`unregister`](#remove-a-device-pg-connect-helper-unregister) can remove them. With
`datumctl`, delete the binding and then the Connector.

### Register with `pg-connect-helper register`

`register` makes the database a device on the network. It needs a
[Datum credential](#datum-credentials) and no other program. For a SQL setup,
pass the key from `pg_connect_public_key()`. `register` then prints the
`pg_connect_configure()` statement to run. `register` runs on any Linux machine, so the
Datum credential never needs to be on the database server:

```sh
pg-connect-helper register --project my-project --name db1 \
    --credentials-file "$HOME/datum.json" \
    --public-key PUBLIC_KEY
```

Registration does the following:

1. Selects the network's only `managed-network-v1` gateway. Use
   `--gateway NAME` to choose one and `--create-gateway` to create it if
   missing. The network and namespace both default to `default`. Override
   them with `--network` and `--namespace`.
2. Creates or reuses the Connector for the public key. An existing Connector must
   have the same public key.
3. Applies the network binding and waits for a Ready status that matches the
   current configuration. Moving to a different gateway can change the
   address. It deletes and recreates a binding stuck at `ConnectorNotFound`.
4. Publishes an AAAA record for `db1.datum.internal` in the network's private
   zone, if you pass `--dns-name db1`. The record set is
   `pg-connect-<name>` with a 30-second TTL. Registration refuses a name
   another record set already publishes.
5. Prints the settings: the `pg_connect_configure()` statement, or, with
   `--key-file`, [the settings for `postgresql.conf`](#register-for-a-setup-in-postgresqlconf).
   The `Ready` line on stderr gives the device address and the network's routes.

The default timeout for registration is 5 minutes. If a new gateway needs
more time, try `--timeout 15m`. After 90 seconds without binding status, the
helper logs a warning and keeps waiting.

Only registration needs Datum API access. Repeat it if the gateway or
binding placement changes, and run the statement it prints. Include `--dns-name`
again to update the record.

### Datum credentials

`register` and `unregister` need exactly one of the following:

| Option | Credential |
| --- | --- |
| `--credentials-file FILE` | A Datum service account file, which you create in the Datum portal. The helper exchanges it for access tokens as needed. |
| `--token-file FILE` | A file that holds one access token. Use `--token-file -` to read the token from standard input. |

Files need an absolute path, mode `0600`, and the same owner as the user who runs
the command. The credential must be allowed to manage Connect objects in the
project, and DNS records if you use `--dns-name`. `unregister` always checks for a
DNS record, so it needs access to both.

An access token isn't renewed. If it can expire before a new gateway is ready, use
a service account file. If you already use `datumctl`, you can pass its token:

```sh
datumctl auth get-token | pg-connect-helper register --token-file - ...
```

`--api-url` overrides the API address. The default is the address in the service
account file, or `https://api.datum.net`. The commands use the standard
`HTTPS_PROXY` and `NO_PROXY` variables.

Both credentials ran against the Datum API on 2026-12-17. An access token
covered the full cycle: `register`, the tunnel, and `unregister`. The service
account test covered login only, with an account that had no roles.

### Check a device: `pg-connect-helper status`

`status` shows what Connect reports for a device: whether its binding is Ready,
its address, and whether the gateway holds a session for it, over which transport
and since when. It takes the same credentials as `register`:

```sh
pg-connect-helper status --project my-project --name db1 \
    --credentials-file /var/lib/postgresql/datum.json
```

```none
binding:  Ready=True reason=Authorized
address:  fd12:3456:789a::5:0:1
location: us-central-1
gateway:  not connected (NoSession)
```

The `gateway` line is the binding's `Connected` condition: `connected over h3
since` a time when Connect reports the session, `not connected` and its reason
when it doesn't, and `not reported` where the gateway reports nothing.

Use `pg_connect_ready()` and `pg_connect_status()` to decide whether the server is
reachable. They show the tunnel from the server's side. Connect doesn't always
report the session: in testing, a binding said `NoSession` for 5 minutes while
the server's tunnel was up over HTTP/3 and carried traffic.

### Remove a device: `pg-connect-helper unregister`

`unregister` deletes the DNS record, the binding, and the Connector that
`register` created, and waits until they are gone. The device loses access to the
network:

```sh
pg-connect-helper unregister --project my-project --name db1 \
    --credentials-file /var/lib/postgresql/datum.json
```

If any of these objects wasn't created by pg-connect, the command deletes nothing.
It keeps the gateway, which other devices can use, and the local key file.

## Server settings

Set these in `postgresql.conf` or with `ALTER SYSTEM`. Only a superuser can change
them. Prefix each name below with `pg_connect.`. Invalid setting values can prevent
PostgreSQL from starting.

A SQL setup needs none of them. `authority`, `vpc`, `key_file`, `grant_file`,
and `policy_file` are only for a [setup in postgresql.conf](#set-up-in-postgresqlconf):
setting any of them makes the worker ignore the SQL setup. The other settings apply
to both, and the [file checks](#checks-at-every-helper-start) run later.

| Setting | Default | Valid values | Applies |
| --- | --- | --- | --- |
| `enabled` | `on` | bool | Restart |
| `database` | `postgres` | database name | Restart |
| `autostart` | `same_server` | `same_server`, `always`, `off`; SQL setups only | Live |
| `instance` | `''` | up to 63 letters, digits, `.`, `_`, `:`, `-`; empty means the timeline decides | Live |
| `helper_path` | `''` | absolute path; empty means `pg-connect-helper` next to `postgres` | Restart |
| `authority` | `''` | non-empty, no whitespace; required in a setup in `postgresql.conf`. With `key_file`, a host name, not an IP address; set `endpoint` to dial an address | New helper |
| `endpoint` | `''` | no whitespace; empty means the authority | New helper |
| `server_name` | `''` | TLS name verified on the provider's certificate; empty means the authority's host | New helper |
| `vpc` | `''` | `namespace/name`; required in a setup in `postgresql.conf` | New helper |
| `ca_file` | `''` | absolute path; empty means system roots | New helper |
| `key_file` | `''` | absolute path | New helper |
| `grant_file` | `''` | absolute path | New helper |
| `policy_file` | `''` | absolute path; required in a setup in `postgresql.conf` | Live |
| `backend_address` | `''` (= `127.0.0.1:` and the server's `port`) | IPv4 `127.x.y.z:port`, port 1-65535 | New helper |
| `listen_port` | `5432` | 1-65535 | New helper |
| `http` | `auto` | `auto`, `h3`, `h2` | New helper |
| `max_connections` | `64` | 1-1024 | Live |
| `max_pending` | `16` | 1-1024 | Live |
| `max_connections_per_peer` | `8` | 1-1024 per matching policy rule | Live |
| `setup_timeout_ms` | `10000` | 1-120000 ms; bounds the backend dial and the peer's handshake | Live |
| `drain_timeout_ms` | `10000` | 1-120000 ms | Live |
| `keepalive_ms` | `5000` | 1000-120000 ms | Live |
| `sandbox` | `on` | bool; see [Confine the helper](#confine-the-helper) | New helper |
| `oauth_issuer` | `''` | `https://...`, no query/fragment/userinfo | New helper |
| `oauth_audience` | `''` | no whitespace; **required with an issuer** | New helper |
| `oauth_identity_claim` | `''` (= `email`) | `email` or `sub` | New helper |
| `oauth_ca_file` | `''` | absolute path; empty means system roots | New helper |
| `oauth_socket` | `''` (= `$PGDATA/pg_connect_oauth.sock`) | absolute path, at most 107 bytes | New helper |
| `oauth_timeout_ms` | `2000` | 50-60000 ms | Live |

A setup in `postgresql.conf` must set exactly one of `key_file` and `grant_file`.
Time settings accept PostgreSQL units (`3s`). On shutdown, the supervisor sends
SIGTERM and waits `drain_timeout_ms` + 2 s before SIGKILL. If you lowered `drain_timeout_ms` while the
helper was running, the supervisor still allows for the highest value it sent.

### Confine the helper

With `sandbox` on, the default, the helper confines itself once it has read its
files: no new privileges, and Landlock and seccomp where the kernel offers them.
Turn it off only to find out whether the confinement stops the helper:

```sql
ALTER SYSTEM SET pg_connect.sandbox = off;
SELECT pg_reload_conf();
```

The change starts a new helper. With `sandbox` off, the helper keeps its limits on
memory, open files and threads. To see what is on, run
`SELECT sandbox, landlock_abi FROM pg_connect_resources();`.

### Apply a change

Run `SELECT pg_reload_conf();`. The *Applies* column says what happens:

- **Live:** the running helper uses the new value, and sessions stay open. Timers
  apply to new sessions. Lowering a limit ends no session, but new ones are refused
  until the count is below it. A policy change resets only the sessions that it
  [no longer allows](operations.md#change-the-admitted-peers).
- **New helper:** the worker stops the helper and starts another. This disconnects the
  tunnelled sessions. PostgreSQL and its other connections keep running.
- **Restart:** restart PostgreSQL.

The worker checks new settings before it stops a helper. If a required setting is
missing, settings conflict, or a file is missing or has the wrong type, size, owner, or
mode, the worker logs `event=reload_refused` and the helper keeps its old settings.

The worker doesn't check what is inside a file, or whether a gateway can be reached. If
you switch to a malformed key, grant, or CA file, the worker stops the running helper, and
the new one exits with code 2. The tunnel is then down until you correct the file or the
setting and run `SELECT pg_reload_conf();` again. A malformed policy file is
different: the running helper rejects it and keeps its old policy and limits.

Correct refused settings before the next restart: PostgreSQL doesn't start
with an invalid combination.

## When the helper exits

While PostgreSQL is running, the worker retries after 1, 2, 4, 8, 16, and then
every 30 seconds. After 60 seconds of helper uptime, the delay resets to 1 second.

Exit 4 means another client took the session with the same credential.
The supervisor then **parks** and logs
`lifecycle event=parked reason=session_replaced` at WARNING.
`pg_connect_ready()` stays false. Stop the other client, then run
`SELECT pg_reload_conf()` or `SELECT pg_connect_start()` (logs `event=unparked`), send SIGINT to the
`pg_connect supervisor` process, or restart the server. The worker doesn't restart
the helper automatically, because the two clients would then take the session from
each other indefinitely.

### When a peer disappears

When a client is revoked, or its host or tunnel fails, the server's own tunnel stays
up and the helper receives no notification. It detects the missing peer with two
timers on each tunnel connection:

- **Idle sessions: TCP keepalive.** Probes start after `keepalive_ms` of inactivity
  and repeat every `keepalive_ms`. Three unanswered probes end the connection.
- **Busy sessions: TCP user timeout.** If the helper has to resend data and hears
  nothing from the peer for 4 × `keepalive_ms`, it resets the connection.

With the default of 5 seconds, the backend of a missing peer ends about 20 to 25
seconds after the peer's last packet. Connect took between 4 and 57 seconds to cut
off a revoked client (measured 2026-12-16), so the total time usually depends on
Connect.

Also configure both ends to detect a lost connection:

- On the server, set `client_connection_check_interval = 1000`, so that a backend
  that is busy in a query notices the closed connection.
- On clients, set
  `keepalives_idle=3 keepalives_interval=2 keepalives_count=3 tcp_user_timeout=10000`.

## Checks at every helper start

Before forking, the worker checks the executable and the files below.
If a check fails, it logs `event=start_refused`, skips the launch, and retries
with the [usual backoff](#when-the-helper-exits).

- `helper_path` must point to an executable regular file owned by root or
  the server user. It must have no group or world write permission, setuid
  or setgid bit, or Linux file capabilities.
- An empty `helper_path` means `pg-connect-helper` in the directory of the
  `postgres` executable, where `make install` puts it.
- The policy, key, grant, and CA files (including `oauth_ca_file`) must be
  regular files owned by the server user and smaller than 64 KiB. The last
  path component cannot be a symlink. Keys and grants require mode `0600`.

After launch, the helper opens and validates the files. It also rejects
group- or world-writable policy and CA files. A startup validation error
here gives `helper_exit` with code 2. PostgreSQL stays running in both cases.

## Status functions

These functions report what the worker and the helper are doing:

- `pg_connect_ready()` is true once the current helper generation sent `S` then `R`.
- `pg_connect_stats()` returns one row with the latest valid statistics. Until the
  current generation sends a sample, every column except `stale` is NULL. `stale`
  is true when no packet has arrived for more than 3 seconds, and the last values
  stay visible.
- `pg_connect_resources()` returns one row from the same sample, with the same
  NULLs and `stale`: the helper's memory, its memory limit, open files and their
  limit, goroutines, threads, and which [confinement](#confine-the-helper) is on.
- `pg_connect_status()` returns the mode (`files` or `sql`), the state, and why.
  The states are `ready`, `starting`, `retrying`, `parked`, `refused`, `stopped`,
  `not_installed`, `not_configured`, `held`, `reading`, `no_database`, and
  `read_failed`.

Only superusers can call these functions until you grant access. In a setup in
`postgresql.conf`, dropping the extension doesn't stop the worker.

## Set up in postgresql.conf

A setup in `postgresql.conf` keeps the device key and the peers in files on the
server. Use it where the settings must live in configuration files. It has no TLS
check and no `pg_connect.autostart`: the tunnel starts with every server that has
the settings.

```conf
shared_preload_libraries = 'pg_connect'
include '/etc/postgresql/pg-connect.conf'   # key_file, authority, vpc from register
pg_connect.policy_file = '/etc/pg-connect/policy'   # a directory of its own: see below
client_connection_check_interval = 1000
```

Keep the policy file in a directory of its own. The sandboxed helper can read
every file in that directory ([the helper's limits](security.md#what-it-may-do)).

At server start, the library checks that `authority`, `vpc`, `policy_file`, and
exactly one of `key_file` and `grant_file` are set. A missing or invalid setting stops
the server from starting, with a message that names it. The first start needs a
server restart; later, most settings [change without one](#apply-a-change).

### Register for a setup in postgresql.conf

Run `register` as the PostgreSQL OS user, with `--key-file`. `register` loads the
device key from that file, or creates an Ed25519 seed in it with mode `0600`. It
writes `key_file`, `authority`, and `vpc` to the `--conf-out` file by atomic rename.
Without `--conf-out`, it prints them to stdout. Choose separate paths for the key
and the configuration file; the user needs write access to both directories.

```sh
pg-connect-helper register --project my-project --name db1 \
    --credentials-file /var/lib/postgresql/datum.json \
    --key-file /var/lib/postgresql/pg-connect.key \
    --conf-out /etc/postgresql/pg-connect.conf
```

The private key stays in the file. The helper refuses a key file that another user
owns: if you run `register` as another user, give the key to the PostgreSQL OS user
afterwards (`chown postgres:postgres`, mode 0600).

To keep Datum credentials off the database server, create the key there and
register its public half elsewhere:

1. On the database server, as the PostgreSQL OS user, create the key. The command
   prints the public key:

   ```sh
   pg-connect-helper keygen --key-file /var/lib/postgresql/pg-connect.key
   ```

2. On another Linux machine, register that public key. `--key-file` is still the
   path on the database server:

   ```sh
   pg-connect-helper register --project my-project --name db1 \
       --credentials-file "$HOME/datum.json" \
       --public-key PUBLIC_KEY \
       --key-file /var/lib/postgresql/pg-connect.key \
       --conf-out pg-connect.conf
   ```

3. Copy `pg-connect.conf` to the database server. It holds no secrets.

### The policy file

Each line of `policy_file` maps a source prefix to the loopback address the helper
connects to PostgreSQL from, like `pg_connect_allow()`. The longest matching prefix
wins, and `#` starts a comment:

```text
# Compute workload "app" in one region: its own login rules in pg_hba.conf
fd12:3456:789a::7:0:0/96  127.0.1.17
# everything else on the network
fd12:3456:789a::/48       127.0.1.18
```

The file must belong to the PostgreSQL OS user and must not be group- or
world-writable. The source must be in `127.0.0.0/8` and must not be `127.0.0.1`.
To apply a change, edit the file and run `SELECT pg_reload_conf()`. If the file has
an error, the helper keeps the old rules.

Use `hostssl` rules in `pg_hba.conf` for these sources: the helper doesn't check for
TLS in this setup.

## Datum identity login (PostgreSQL 18+)

`make` builds a second module, `pg_connect_oauth.so`, when `pg_config --version` is 18 or later
(it needs `libkrb5-dev` / `krb5-devel` because `libpq/oauth.h` includes `gssapi.h`; `make PG_OAUTH=no`
skips it, and 15-17 never build it). It is an OAuth *validator*: it hands the bearer token to the
helper, which verifies it (JWKS, signature, issuer, audience, expiry) and returns the identity. The
validator holds no crypto and does no HTTP.

```conf
# postgresql.conf
shared_preload_libraries = 'pg_connect'
oauth_validator_libraries = 'pg_connect_oauth'
pg_connect.oauth_issuer = 'https://auth.datum.net'
pg_connect.oauth_audience = 'my-database-audience'      # dedicated to THIS database, see below
#pg_connect.oauth_identity_claim = 'email'              # or 'sub'
#pg_connect.oauth_socket = '/run/postgresql/pg_connect_oauth.sock'   # if $PGDATA is too long
#pg_connect.oauth_timeout_ms = 2000
```

```conf
# pg_hba.conf (TLS only)
hostssl all all 0.0.0.0/0  oauth issuer="https://auth.datum.net" scope="openid email" validator=pg_connect_oauth map=datum
# pg_ident.conf: identity (the email or sub claim) -> database role
datum  alice@example.com  alice
```

- **The audience must be dedicated to this database.** Datum's `datumctl` tokens carry `datumctl`'s own client
  id in `aud`. Do **not** put that value in `oauth_audience` in production: any `datumctl` token (which also
  controls its owner's Datum account) could then log in. Treat such a setup as a lab only.
- The audience is required with an issuer; `oauth_audience`, `oauth_identity_claim`, and `oauth_ca_file`
  without an issuer stop the server. They take effect only with `pg_connect.enabled = on` (the supervisor
  starts the helper's verifier; it works whether or not the tunnel is up). `oauth_socket` and
  `oauth_timeout_ms` are also read by the validator when `pg_connect` is not preloaded (plain placeholders).
- **Socket path.** The default is `$PGDATA/pg_connect_oauth.sock` (the data directory is mode 0700, owned by the
  server user). A Unix socket path is limited to 107 bytes: if `$PGDATA` is too long, the server refuses to
  start with a message naming `pg_connect.oauth_socket`; set a short absolute path. The helper creates the
  socket with mode 0600 and answers only its own uid; the validator sends a token only to a listener of the
  server's own uid.
- **Fail closed, never hang.** If the helper is missing, refusing, slow, or sends a malformed reply, the login
  is refused within `oauth_timeout_ms` and the log shows `pg_connect_oauth: ... (failing closed)`. Rejections
  log `token rejected by the helper for role "r": reason=<reason>`; tokens are never logged.
- The helper fetches the issuer's discovery document and JWKS over the **host** network. It uses `HTTPS_PROXY`
  and `NO_PROXY` from its environment, which pg_connect doesn't set. `oauth_ca_file` replaces
  the system roots for that TLS (test or private issuers).
- Only RS256 and ES256 JWTs are accepted. `email` identities with `email_verified: false` are refused.
- Not available: OAuth counters in `pg_connect_stats()` (the status packet has none); the helper logs
  counters every 5 minutes. See the contract, section 7.
