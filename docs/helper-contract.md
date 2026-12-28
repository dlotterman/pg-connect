# Supervisor ↔ helper contract (`pgc-supervised-v2`)

The PostgreSQL [worker](../src/pg_connect.c) starts and supervises the
[Go helper](../helper/cmd/pg-connect-helper/serve.go). Both sides must agree
on the launch word `pgc-supervised-v2`, the configuration message `PGCC0001`, the
exit codes, and the status packet `PGCS0002`. These identifiers are independent of the package version.

For a startup failure, check [launch](#1-launch) and [exit codes](#4-exit-codes).
For a running helper, distinguish the one-time readiness message from the
periodic [status packets](#2-status-channel-fd-3).

## 1. Launch

The supervisor launches the helper with exactly these arguments.

```text
<helper_path> pgc-supervised-v2 --status-fd 3 --config-fd 4
```

An empty `pg_connect.helper_path` means `pg-connect-helper` in the directory of
the `postgres` executable, where `make install` puts it.

### Before exec

- The configuration is queued before `fork`; the child makes no PostgreSQL calls.
- All signals are blocked across `fork`. The child resets them to `SIG_DFL` and
  unblocks them before `exec`.
- fds ≥ 5 are closed, stdin is `/dev/null`, and stdout/stderr go to the
  server log.
- Parent-death SIGKILL is armed, followed by a `getppid()` check.
- The executable must be a regular file, owned by root or the server user, not
  group- or world-writable, with no setuid/setgid bit and no
  `security.capability` xattr.

### After exec

- The worker passes `pgc-supervised-v2` as the first argument. An unknown
  launch word causes exit 2 without a write to fd 3. The other supported
  [modes](../helper/README.md#choose-a-mode) run outside the supervisor.
- Any other argument, or an unknown, missing, or invalid setting: exit 2.
- fd 3 must be a `SOCK_DGRAM` socket and fd 4 a `SOCK_SEQPACKET` socket. The helper
  sets `FD_CLOEXEC` on both.
- First the helper sets its resource ceilings: no core files, not dumpable, an OOM
  score of 1000, at most 2176 descriptors and 512 threads, and a memory limit of
  64 MiB plus 2.5 MiB per `max-connections`. Then it reads its files. With `sandbox`
  on, it then confines itself (no new privileges, Landlock, seccomp) before it sends
  `S`. If confinement fails, it exits with code 1. A kernel without Landlock or
  seccomp isn't a failure: `pg_connect_resources()` shows what is on.

### Configuration channel (fd 4)

The worker sends every setting over fd 4, a `SOCK_SEQPACKET` socket. Nothing but
descriptor numbers is on the command line, where other users can read it.

- A message is the 8-byte ASCII header `PGCC0001`, then NUL-terminated strings:
  name, value, name, value. It is at most 128 KiB, and at most
  `net.local.seqpacket.maxseqpacket` bytes (64 KiB by default) on FreeBSD, which
  splits longer messages. The worker refuses to send a longer message.
- The worker sends each message with `MSG_EOR`. FreeBSD keeps the boundary between
  queued messages only when the sender marks it.
- Each message carries the whole configuration. Settings with an empty value are
  left out, which means the default.
- The worker queues the first message before it forks. If none arrives within 5
  seconds, or if it is invalid, the helper exits with code 2.
- On a configuration reload, the worker sends a new message if only settings marked
  **live** below changed, or if nothing changed. The helper reads the policy file
  again and applies the message whole, or logs an error and keeps everything as it was.
- When the setup comes from SQL (section 6), a committed change does the same. The
  worker sends nothing if the message is unchanged.
- If any other setting changed, the worker stops the helper and starts a new one.
- The worker never blocks on fd 4. If the queue is full, the helper has stopped
  reading, and the worker replaces it.
- If the worker closes its end, the helper drains its sessions and exits, as on
  SIGTERM.

### Settings

`run` accepts the same names as flags, with two leading dashes.

| Name | GUC | Default | Live | Notes |
| --- | --- | --- | --- | --- |
| `authority` | `pg_connect.authority` | (required) | | Provider `:authority` |
| `endpoint` | `pg_connect.endpoint` | `''` | | Dial address if not the authority |
| `server-name` | `pg_connect.server_name` | `''` | | TLS name to verify; empty means the authority's host |
| `vpc` | `pg_connect.vpc` | (required) | | `namespace/name` |
| `ca-file` | `pg_connect.ca_file` | `''` | | Absolute path; empty means system roots |
| `key-file` | `pg_connect.key_file` | `''` | | Ed25519 seed; signs `dck1`. Exactly one of `key-file`, `grant-file` and `key` |
| `grant-file` | `pg_connect.grant_file` | `''` | | Bearer grant JSON, re-read on every attempt |
| `key` | (SQL setup) | `''` | | The Ed25519 seed itself, as 64 lowercase hex digits. Supervised mode only |
| `policy` | `pg_connect.policy_file` | (required) | Yes | Absolute path. Exactly one of `policy` and `policy-text` |
| `policy-text` | (SQL setup) | `''` | Yes | The policy itself, in the policy file format. Supervised mode only |
| `backend` | `pg_connect.backend_address` | `127.0.0.1:<port>` | | IPv4 loopback host:port; the default uses the server's `port` |
| `listen-port` | `pg_connect.listen_port` | `5432` | | On the gVPC address |
| `http` | `pg_connect.http` | `auto` | | `auto` \| `h3` \| `h2` |
| `max-connections` | `pg_connect.max_connections` | 64 | Yes | Global open sessions |
| `max-pending` | `pg_connect.max_pending` | 16 | Yes | Backend dials in progress |
| `max-connections-per-peer` | `pg_connect.max_connections_per_peer` | 8 | Yes | Per policy rule |
| `setup-timeout-ms` | `pg_connect.setup_timeout_ms` | 10000 | Yes | Backend dial and peer handshake deadline |
| `drain-timeout-ms` | `pg_connect.drain_timeout_ms` | 10000 | Yes | SIGTERM drain |
| `oauth-issuer` | `pg_connect.oauth_issuer` | `''` | | See section 7 |
| `oauth-audience` | `pg_connect.oauth_audience` | `''` | | Required with an issuer |
| `oauth-identity-claim` | `pg_connect.oauth_identity_claim` | `email` | | `email` \| `sub`; omitted if empty |
| `oauth-ca-file` | `pg_connect.oauth_ca_file` | `''` | | Optional; omitted if empty |
| `oauth-socket` | `pg_connect.oauth_socket` | `$PGDATA/pg_connect_oauth.sock` | | Passed (resolved) whenever the issuer is set |
| `keepalive-ms` | `pg_connect.keepalive_ms` | 5000 | Yes | TCP keepalive on tunnel and backend sockets; 1000..120000 (kernel resolution is 1 s) |
| `sandbox` | `pg_connect.sandbox` | `on` | | `on` \| `off`. Confine the helper; see [the helper's limits](security.md). The worker sends it only when it is `off` |
| `require-tls` | (SQL setup) | `off` | Yes | `on` \| `off`. With `on`, refuse a peer whose session doesn't start TLS; see [The TLS check](#the-tls-check). The worker sends it only for a SQL setup |

Timers apply to sessions that start after the change. Lowering a limit ends no
session: new ones are refused until the count is below it.

The helper publishes the policy file and `require-tls` as one table, so a peer is
admitted under the old rules and the old TLS setting, or under both new ones, never
a mix. Each session takes the TLS check from the table it is admitted under.
Turning the check on closes every session admitted while it was off, with TLS or
without, because the helper didn't look at them. They count as closed by a reload.

### The TLS check

The tunnel ends at the Connect gateway, so a session without TLS would pass the
gateway in clear text. With `require-tls on`, the helper reads what each peer sends
first, within `setup-timeout-ms`, before it relays anything:

| The peer sends | The helper |
| --- | --- |
| An `SSLRequest` | Passes it to PostgreSQL. If the server answers `S`, passes that back and starts the relay. If it answers `N` (`ssl = off`), the helper doesn't pass that on, because a client with `sslmode=prefer` would then send its startup message in clear text. It answers with a `FATAL` error with SQLSTATE `28000` and closes. libpq shows only `server sent an error response during SSL exchange`; the helper's log has the reason. |
| A TLS ClientHello (direct TLS, `sslnegotiation=direct`, PostgreSQL 17+) | Starts the relay. The helper only sees that the first byte opens a TLS handshake. |
| A `GSSENCRequest` | Answers `N` itself, once, so that the client asks for TLS next. GSSAPI encryption isn't available with the check on. |
| A `CancelRequest` | Passes it. It holds only a process ID and a cancel key, and most clients send it without TLS. |
| Anything else, such as a startup message | Reads the message, answers with a `FATAL` error with SQLSTATE `28000`, and closes. |

Every byte the helper reads is passed on or answered, so the relay starts at the
next byte. A refusal is logged as `refused: ...`, at most one line a second. It isn't
counted in `PGCS0002`.

What the check does and doesn't do:

- It keeps every session from running in clear text through the gateway.
- It doesn't do or verify TLS. PostgreSQL does the handshake, and the client
  verifies the server's certificate. Use `sslmode=verify-full` where the
  certificate and the name allow it.
- It can't stop a client from sending in clear text. A client set not to use TLS
  (`sslmode=disable`) sends its startup message first. That message has the user
  name, the database and the application name, and it passes the gateway before
  the helper refuses it. No password or query follows. The helper never tells a
  client to go on without TLS.

### Configuration and file checks

The worker and helper validate inputs at different times.

| Stage | Checks | Failure |
| --- | --- | --- |
| Library initialization | Raw PostgreSQL settings, plus required combinations when enabled and set up in `postgresql.conf` | PostgreSQL startup fails |
| Worker before each fork | Executable checks above. Data files must have absolute paths, be regular files owned by the server user, and be smaller than 64 KiB. Keys and grants require mode `0600`. | Log `start_refused` and retry |
| Helper before `S` | Open each data file with `O_NOFOLLOW`, check the descriptor, and validate the contents. Refuse group- or world-writable policies and CA bundles. | Exit 2 for invalid inputs |

Data files include the key or grant, policy, and both CA bundles. The helper
accepts up to and including 64 KiB when run directly. The worker's stricter
limit applies to supervised startup. Both reject a symlink in the final
path component.

On a reload, the worker checks the required combinations again. Before it replaces a
helper, it also checks the data files as in the second row. If a check fails, it logs
`reload_refused`, and the running helper keeps its settings. The worker doesn't read file
contents, so a malformed key, grant, or CA file passes: the old helper stops, and the new
one exits with code 2.

At startup the helper checks that the grant's `vpc`, if present, matches
`vpc`. It checks file permissions and reads the grant on every connection
attempt. A policy reload also repeats the file checks.

## 2. Status channel (fd 3)

Datagrams only; the helper never blocks on fd 3 (non-blocking sends; drop the
datagram on `EAGAIN`).

| Datagram | When |
| --- | --- |
| `S` (1 byte) | Once, after validating the configuration and before starting the tunnel |
| `R` (1 byte) | Once, the first time the listener is bound on an assigned address, after a stats packet that shows it |
| `PGCS0002` stats (296 bytes) | At publisher startup after `S`, once per second, when the tunnel state or address changes, and at shutdown |

**Stats packet:** the 8-byte ASCII header `PGCS0002`, then 36 little-endian
`u64` words. The C side parses byte by byte; never cast the wire to a struct.
Words 0 to 27 are those of `PGCS0001`, the 232-byte packet of earlier versions.

| Word | Meaning |
| --- | --- |
| 0 | sequence, starts at 1, strictly increasing |
| 1 | `CLOCK_MONOTONIC` milliseconds at sampling |
| 2 | state: 0 connecting, 1 up, 2 fallback (h2), 3 down, 4 revoked |
| 3 | transport: 0 none, 1 h3, 2 h2 |
| 4 | reconnects (cumulative) |
| 5, 6 | tunnel packets in / out |
| 7, 8 | tunnel bytes in / out |
| 9 | tunnel packets dropped |
| 10 | serving (0/1): the SYN handler serves the assigned address. It stays 1 while the tunnel is down, and is 0 before the first address, during an address change and while draining |
| 11, 12 | assigned address, high / low 64 bits (big-endian halves of the IPv6 address); 0 when unbound |
| 13 | registered sessions, including pending peer handshakes after a successful backend dial |
| 14 | sessions accepted (cumulative; completed the handshake) |
| 15 | refused: no policy match (cumulative, refused at SYN) |
| 16 | refused: global limit |
| 17 | refused: per-rule limit |
| 18 | refused: pending limit |
| 19 | backend dial failures |
| 20, 21 | bytes peer → backend / backend → peer (cumulative) |
| 22 | sessions closed by policy reload |
| 23 | sessions closed by address change |
| 24 | policy generation (increments on each successful load) |
| 25 | policy rule count |
| 26 | last tunnel setup latency in ms (0 if never up) |
| 27 | reserved, must be 0 |
| 28 | helper resident memory in bytes |
| 29 | the Go runtime's memory limit in bytes |
| 30 | open file descriptors |
| 31 | file descriptor limit (`RLIMIT_NOFILE`) |
| 32 | goroutines |
| 33 | OS threads |
| 34 | sandbox: bit 0 no new privileges, bit 1 not dumpable, bit 2 Landlock files, bit 3 Landlock network, bit 4 Landlock scopes, bit 5 seccomp; bits 8 to 15 the Landlock ABI, 0 without Landlock; other bits 0 |
| 35 | reserved, must be 0 |

**Supervisor validation** (reject the packet, log `status_unavailable`, close
the channel). The packet must satisfy all of:

- length is 296 and the header matches;
- the sequence is greater than the last one;
- the monotonic time is not earlier than the last and not in the future;
- `state ≤ 4` and `transport ≤ 2`;
- `transport = 0` iff `state ∈ {0, 3, 4}`;
- `bound ≤ 1`, and `bound = 0` ⇒ the address words are 0;
- `bound = 1` ⇒ the address words are not both 0;
- `open ≤` the highest `max_connections` sent to this helper;
- words 28 to 33 are at most 2^63 − 1 (`resource_out_of_range`);
- word 34 has no bit outside `0xFF3F` (`sandbox_out_of_range`);
- words 27 and 35 are 0 (`reserved_word_nonzero`).

A packet that passes these checks but is more than 3 s old was queued while the
supervisor couldn't run, such as when it was stopped or the host was frozen. The
supervisor drops it, keeps the channel open, and logs `status_dropped` once and
then `status_resumed dropped=N` at the next fresh packet.

After a rejection, `pg_connect_status()` says why in `detail`, and the state stays
`starting` until a new helper starts: the helper may still be serving the tunnel.

Only `S` and `R` from the current generation count. These are protocol errors
that close the channel: a second `S`, a second `R`, `R` before `S`, or a
packet before `S`.

State `up` with transport `h2` is legal: a forced `http` of `h2` reports `up`.
A replaced session has no wire state; the helper reports `down` and exits
with code 4. The helper attempts a final snapshot on shutdown. The supervisor
uses `waitid(WNOWAIT)` to check that the child is alive before accepting
`R` or a stats packet.

## 3. Signals

| Signal | Supervisor (worker) | Helper |
| --- | --- | --- |
| SIGHUP | Read the configuration files, then use [fd 4](#configuration-channel-fd-4) | Ignored. (`run` reads the policy file again.) |
| SIGTERM | Send TERM, wait 2 s more than the highest `drain_timeout_ms` sent to this helper, then KILL | Close the listener, let sessions finish up to `drain_timeout_ms`, close the rest, exit 0 |
| SIGINT | Restart the helper (new generation) | As SIGTERM, but drain for at most 1 second. Supervised mode only |

The worker sends SIGINT when another helper takes over at once: on SIGINT to the
worker, when changed settings need a new helper, and when the queue on fd 4 is
full. It then waits 2 s more than the shorter of 1 second and the highest
`drain_timeout_ms`. Stopping the tunnel, with `pg_connect_stop()` or at server
shutdown, sends SIGTERM.

After draining, the helper shares up to 1.5 seconds of cleanup time across
the tunnel, outstanding handshakes, and optional OAuth server. Closing the
device interrupts pending handshakes and blocked packet writes. The helper
attempts a final status update before exiting.

## 4. Exit codes

| Code | Meaning | Supervisor action |
| --- | --- | --- |
| 0 | Clean stop after SIGTERM | None, if stopping; otherwise restart with backoff |
| 1 | Setup failure (netstack, runtime) | Restart with backoff |
| 2 | Bad configuration or launch contract | Restart with backoff, log at WARNING |
| 3 | Credential revoked: with a key, a 403, or 401s for 30 s; with a grant, refused twice | Restart with backoff |
| 4 | Session replaced by another client | **Park** and wait for operator action. Log `event=parked reason=session_replaced` at WARNING. Resume on `pg_reload_conf()` (`event=unparked`), `pg_connect_start()`, SIGINT to the worker, or a server restart |
| 5 | Own netstack died | Restart with backoff |
| 6 | SDK client ended unexpectedly | Restart with backoff |

**Restart delay.** Wait 1, 2, 4, 8, 16, and then 30 seconds. Reset the delay
after the helper stays alive for 60 seconds.

**Session replacement.** Two helpers using the same credential can repeatedly
take the session from each other. When connect-go returns `ErrReplaced`, the
helper exits with code 4. The worker waits for an operator to
[resume it](operations.md#exit-codes-and-what-the-supervisor-does).

**Shutdown order.** Resetting live sessions writes TCP resets to the userspace
stack. A write can block until the SDK reads it or the device closes. If the
SDK has already stopped (exits 3, 4 and 6), close the device before resetting
sessions. Otherwise allow up to one second for resets and client shutdown
before closing the device.

## 5. Admission rules (helper)

- The helper checks policy at **SYN time** using `tcp.Forwarder` from the
  gVisor TCP/IP library. An unknown source gets an RST and allocates no socket.
- **Policy file format:** `<ipv6-prefix> <127.x.y.z>`, `#` comments. The
  prefix must be canonical IPv6. The source must be in 127.0.0.0/8 and **not**
  127.0.0.1. Duplicate prefixes are an error. Longest match wins.
- **Limits:** pending (backend dials in progress) → global open → per-rule
  open. Limits are counted with permits released on every path. A refusal is
  an RST before any backend dial.
- **Backend dial:** bind the mapped loopback source with no fallback, with the
  timeout `setup_timeout_ms`.
- **Resource exhaustion.** Backend dials share a delay after `EMFILE`,
  `ENFILE` or `ENOBUFS`. It starts at 10 ms and doubles up to 1 second.
  A successful dial clears the delay.
- **Policy reload.** Replace the table atomically. A bad file keeps the old table.
  Reset sessions whose peer no longer maps to the same loopback source, and keep
  the others.
  Charge them to the new matching rule. A merge may put a rule over its
  limit. Refuse new sessions until the count drops below the limit.
- **Keepalive:** `keepalive_ms` on both the gonet and the backend socket.
- **Address change:** close the sessions bound to the old address, rebind,
  count them in word 23. The same address is a no-op.
- **Never log credentials or tokens.**

### Handshakes and resets

- The backend is dialed **before** the peer's handshake completes, so a dead
  backend also gives the peer an RST. A SYN can wait up to
  `setup_timeout_ms` for the dial. The peer then has another
  `setup_timeout_ms` to complete its handshake; if it doesn't, the helper
  resets the connection and closes the backend connection.
- When one side finishes sending, the helper forwards the TCP half-close
  and keeps copying the reply. A failed half-close ends both sides so the
  reverse copy cannot get stuck waiting for a reply.
- Sessions the helper ends on purpose (reload, address change, drain
  deadline, shutdown) are reset (RST), not closed with FIN.
- After an address change, connect-go drops packets from the old prefix, so
  the RST can't leave and peers learn only by timeout. Keeping the old address
  on the NIC would not help, because connect-go filters both directions and
  switches its prefix before the helper hears of the change. Any fix belongs
  in connect-go.
- See [address changes and dead peers](research/design-notes.md#address-changes-and-dead-peers)
  for measurements and [configuration](configuration.md#when-a-peer-disappears)
  for client and server timeouts.
- The TCP forwarder silently drops SYNs beyond 2112 requests in flight, which
  is twice the largest `max_pending` plus 64.

## 6. SQL functions

`CREATE EXTENSION pg_connect` installs the functions in one database. The
cluster starts the worker when the library is preloaded and
`pg_connect.enabled` is on, which is the default.

- `pg_connect_version()` returns the loaded module's version as text.
- `pg_connect_ready()` returns true after the current helper sends `S` then
  `R`. It records startup readiness. Check fresh statistics for current health.
- `pg_connect_stats()` returns one row. The
  [SQL install script](../sql/pg_connect--0.3.0.sql) defines the column order
  and types. Unsigned counters use `numeric` and `sessions_open` uses `bigint`.
- `pg_connect_resources()` returns one row from the same sample: words 28 to 33 as
  `bigint`, `sandbox` as a `text[]` of what is on, in the order `seccomp`,
  `landlock-fs`, `landlock-net`, `landlock-scope`, `no-new-privs`, `not-dumpable`
  (empty when nothing is), and `landlock_abi` as an `integer`.
- `pg_connect_status()` returns the mode (`files` or `sql`), what the worker is
  doing, and why.

Before the first valid sample of a generation, every field of `pg_connect_stats()`
and `pg_connect_resources()` except `stale = true` is NULL. After three seconds without a fresh sample, `stale`
becomes true and the last values remain visible. Counters reset with each
generation. The install script revokes public access to every function but `pg_connect_version()`.

### SQL setup

If none of `pg_connect.authority`, `vpc`, `key_file`, `grant_file` and
`policy_file` is set, the setup comes from SQL. The worker holds no database
connection. To read the setup, it starts a short-lived reader worker that
connects to the database that `pg_connect.database` names, `postgres` by default,
reads two tables of the extension, `pgconnect.settings` and `pgconnect.peers`,
passes them back through a shared-memory queue, and exits. The worker sends the
gateway as `authority` and `vpc`, the device key as `key`, and the peers as
`policy-text`. All other settings still come from `postgresql.conf`.

- Only the functions write the tables. Row-level security without a policy hides
  the rows from every role but a superuser, including `pg_read_all_data`. Writes are
  invisible to logical decoding, the key columns keep no statistics, and
  `pg_dump` doesn't dump extension tables.
- The helper makes the key: `pg_connect_public_key()` runs `pg-connect-helper
  keygen --key-file -`, which prints `<seed hex> <public key hex>` and stores nothing.
  The key reaches the server through a pipe. No function returns it.
- A change takes effect when its transaction commits. A commit callback wakes the
  worker, which reads both tables with one snapshot and never waits for a lock. A
  savepoint rollback takes back what its functions asked for. `PREPARE TRANSACTION`
  is refused after a change or `DROP EXTENSION pg_connect`.
- `pg_connect_allow()` hands out each loopback address automatically only once.
- `DROP EXTENSION` stops the tunnel.
- `pg_connect_start()` records the timeline and `pg_connect.instance`. With
  `pg_connect.autostart = same_server`, the default, a started tunnel starts by
  itself only where they match (the instance when it is set, otherwise the
  timeline). Otherwise the status is `held`. `always` skips the check, and `off`
  needs a `pg_connect_start()` after each server start, which it records too. The
  worker compares only what the setup itself recorded, so starting one setup never
  lets another start.
- A SQL setup sends `require-tls`, `on` unless `pg_connect_configure(require_tls =>
  false)` turned it off. A change applies to the running helper.
- The reader needs a free `max_worker_processes` slot for the moment it runs.
- `CREATE`, `ALTER` and `DROP DATABASE` of any database also wake the worker.
  `DROP DATABASE` and `CREATE DATABASE ... TEMPLATE` work on the setup database.
- A missing database stops the tunnel with the status `no_database`. The worker
  reads again when a database is created or renamed, an extension changes, or the
  server reloads its configuration.
- Any other failed read is logged, keeps the setup already read, and is tried
  again after 1 second, doubling up to 30. With no setup read yet, the status is
  `read_failed`.

## 7. OAuth verification

PostgreSQL 18+ can log users in with an OAuth access token (a Datum identity).
The server-side validator module `pg_connect_oauth` (`src/pg_connect_oauth.c`)
sends the token over a Unix socket. The helper verifies it using the host
network and standard proxy settings, independently of tunnel health.
See [authentication](authentication.md) for PostgreSQL and HBA configuration.
Datum identity login is for labs only until a database-specific audience is
available.

### 7.1 Settings

Passed by the supervisor only when `pg_connect.oauth_issuer` is set. Rules (exit 2
otherwise): `oauth-issuer` requires `oauth-audience` and `oauth-socket`; the
other `oauth-*` settings are refused without an issuer.

| Name | Rule |
| --- | --- |
| `oauth-issuer` | `https://host[:port][/path]`, no userinfo, query or fragment; compared **exactly** with `iss`. A build with the `testhooks` tag also accepts `http://` (never the production binary) |
| `oauth-audience` | no whitespace or control characters. Use a value dedicated to this database (7.5) |
| `oauth-identity-claim` | `email` (default) or `sub` |
| `oauth-ca-file` | absolute path, file rules of section 1; **replaces** the system roots for the issuer's TLS (for test or private issuers) |
| `oauth-socket` | absolute path, at most 107 bytes (the `sun_path` limit) |

The helper also has a mode without a tunnel, `pg-connect-helper oauth-serve
<the --oauth-* flags> [--log-level L]`, for tests and for installations that
only want Datum login.

### 7.2 Socket

- The helper binds the socket before it sends `S` and removes it on exit, except
  under the sandbox, where Landlock forbids removing files. A stale
  socket file (nobody listening, owned by us) is replaced; a live one, a
  non-socket file or a socket of another user makes the start fail (exit 1).
- Created with mode `0600` (umask at bind, then `chmod`).
- **Both ends check `SO_PEERCRED`.** The helper answers only peers whose uid
  equals its own euid (others are closed without being read). The validator
  sends the token only after `getsockopt(SO_PEERCRED)` shows the listener's uid
  equals the server's euid, so a process squatting on the path cannot collect
  tokens.
- Path: `pg_connect.oauth_socket`, default `$PGDATA/pg_connect_oauth.sock`.
  `$PGDATA` is mode 0700 and owned by the server user, which is the safest
  location, but a long data directory can exceed 107 bytes. The supervisor then
  refuses to start (message names the setting) and the operator sets an explicit
  short path such as `/run/postgresql/pg_connect_oauth.sock`. One full-path GUC
  was chosen over a directory GUC: one setting, no joining rules; the
  supervisor and validator share one resolver (`src/pg_connect_oauth.h`).

### 7.3 Protocol

One request per connection, one line of JSON each way (`\n`-terminated, UTF-8):

```text
-> {"v":1,"token":"<compact JWS>","role":"<requested role>"}
<- {"v":1,"ok":true,"authn_id":"<identity>"}
<- {"v":1,"ok":false,"reason":"<fixed string>"}
```

- Request line at most **17408 bytes** (16 KiB token plus 1 KiB envelope; a
  strict 16 KiB line would leave no room for a 16 KiB token). `v` must be 1; all
  three members are required; unknown members, trailing data and a missing
  newline are `bad_request`; `role` is 1..512 bytes. `role` is only for the
  validator's log and is not checked by the helper; `pg_ident` maps.
- Reply at most 4096 bytes. `authn_id` is non-empty, at most 512 bytes, valid
  UTF-8, no control characters. The token is never echoed. The helper encodes
  without HTML escaping; the validator decodes every JSON escape including
  `\uXXXX` surrogate pairs, and refuses unknown or duplicate keys, a missing
  `authn_id` on `ok`, or an `authn_id` on failure.
- The helper allows 5 seconds for reading and verifying the request and
  another 2 seconds to write the reply. It handles at most 64 requests at
  once and replies `busy` beyond that limit.
- Reasons: `malformed_token token_too_large jwe_not_supported unsupported_alg
  missing_kid unknown_kid key_alg_mismatch bad_signature jwks_unavailable
  bad_claims issuer_mismatch audience_mismatch expired not_yet_valid
  missing_identity_claim email_not_verified bad_request request_too_large busy
  internal_error`.

### 7.4 Failure behavior (validator)

The validator fails closed. One deadline,
`pg_connect.oauth_timeout_ms` (default 2000, 50..60000), covers connect, send
and receive, with `poll` and `EINTR` handled; partial reads and writes are
looped. Helper missing (`ENOENT`), refusing, owned by another uid, silent,
slow, over-long, or malformed in its reply: not authorized, one `LOG` line
(`pg_connect_oauth: ... (failing closed)`). A helper rejection is logged as
`token rejected by the helper for role "r": reason=<reason>`; on PG19 the reason
is also set as `error_detail`. `authn_id` is returned `pstrdup`ed.

### 7.5 Token rules

- Compact JWS only, at most 16 KiB; JWE (5 parts, or an `enc` header) is refused.
- **RS256 and ES256 only.** `none`, HS*, PS*, RS384 etc. are refused before any
  key is looked at. A header `crit` is refused. The key must match: RSA at least
  2048 bits for RS256, P-256 for ES256; a JWK `use` other than `sig` or an `alg`
  that differs from the token's is skipped. `kid` is required. `jku`, `jwk` and
  `x5u` headers are ignored, never followed.
- `iss` equals the issuer exactly; `aud` (string or array) contains the audience;
  `exp` is required; `exp`, `nbf` and `iat` (when present) use 60 s skew.
- `authn_id` is the configured claim: a non-empty string without control
  characters or surrounding blanks. With `email`, an explicit
  `email_verified: false` is refused (an absent claim is accepted).
- **Audience.** `aud` must be a value dedicated to this database. A `datumctl`
  token carries `datumctl`'s own client id in `aud`; accepting it would let every
  `datumctl` token (which also controls the user's Datum account) log in. That is
  acceptable in a lab only, never in production.
- Claims are examined only after the signature verifies. Tokens are never
  logged; the only token-derived log value is the first 4 bytes (8 hex digits)
  of SHA-256 of `jti` for accepted tokens. Reasons are fixed strings.

### 7.6 Keys

Discovery document (`<issuer>/.well-known/openid-configuration`, its `issuer`
must equal ours, `jwks_uri` must be https), then the JWKS, over the host network
with verified TLS 1.2+, no redirects, 10 s per fetch, bodies capped (256 KiB,
1 MiB, 64 keys). The cache lifetime is `Cache-Control: max-age` clamped to
5 min..24 h (15 min when absent). A background refresh runs at 3/4 of the
lifetime (retry after 1 min on failure). An unknown `kid`, or an expired cache,
triggers one refresh at most once per **30 s** (the first load is counted, so a
key published seconds after start-up is seen after at most 30 s). If the issuer
is unreachable, keys up to 24 h old keep serving known `kid`s; older ones are
never used (`jwks_unavailable`). A key withdrawn at the issuer can remain
trusted for up to the cache lifetime.

### 7.7 Settings (GUC table)

All `PGC_SIGHUP`, `GUC_SUPERUSER_ONLY`. Defined by `pg_connect`, validated
in `_PG_init` from the raw text like the others, and read by the validator with
`GetConfigOption`, so they also work as plain placeholders when `pg_connect` is
not preloaded.

| GUC | Default | Rule | Passed as |
| --- | --- | --- | --- |
| `pg_connect.oauth_issuer` | `''` | `https://...` | `oauth-issuer` |
| `pg_connect.oauth_audience` | `''` | required with an issuer | `oauth-audience` |
| `pg_connect.oauth_identity_claim` | `''` (= email) | `email` \| `sub` | `oauth-identity-claim` |
| `pg_connect.oauth_ca_file` | `''` | absolute path, file rules at each start | `oauth-ca-file` |
| `pg_connect.oauth_socket` | `''` (= `$PGDATA/pg_connect_oauth.sock`) | absolute, at most 107 bytes | `oauth-socket` |
| `pg_connect.oauth_timeout_ms` | `2000` | 50..60000 | (validator only) |

An issuer without an audience, or an audience, claim or CA file without an issuer,
stops the server from starting (when `pg_connect.enabled`).

### 7.8 Counters

OAuth counters stay out of `PGCS0002`. Words 27 and 35 remain reserved and zero.
The helper logs cumulative counts every five minutes if they changed and
again on exit.
