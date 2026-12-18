# Design: set up pg-connect from SQL

[Research notes](README.md) · [Documentation](../README.md)

Status: accepted on 2026-12-17. All four steps are built; see the list at the end.
Statements marked *measured* were tested on PostgreSQL 15 and 19 with a small test extension.

## Goal

pg-connect should be self-contained in PostgreSQL. After the package is installed
and preloaded, an administrator sets it up and changes it from SQL. No step needs a
shell on the server, a file on the server, a Datum login on the server, or, after
the first start, a restart.

## What it looks like

`shared_preload_libraries = 'pg_connect'` is the only required setting. Then:

```sql
CREATE EXTENSION pg_connect;
SELECT pg_connect_public_key();                 -- creates the device key on first use
-- Elsewhere: pg-connect-helper register --public-key ... prints the next statement.
SELECT pg_connect_configure(authority => 'gateway.example', vpc => 'my-namespace/my-vpc');
SELECT pg_connect_allow('fd12:3456:789a::/48'); -- admit peers
SELECT pg_connect_start();
```

`pg_connect_deny()`, `pg_connect_stop()`, and `pg_connect_rotate_key()` complete the
set. Changes take effect when the transaction commits.

`CREATE EXTENSION` still only installs SQL objects. The tunnel starts after
`pg_connect_start()`. The worker and the helper still belong to the cluster, and
read their settings from one database, named by `pg_connect.database` (default
`postgres`). The existing file settings keep working: if any of `authority`, `vpc`,
`key_file`, `grant_file` and `policy_file` is set, the worker ignores the tables.

## Where the device key lives

Decision: in a table that the extension owns, written only by C functions.

| | Table | File in the data directory |
| --- | --- | --- |
| Survives a failover to a physical standby | Yes, through WAL | Only if the file was there when the standby was created |
| Works if the server's disk is temporary | Yes | No |
| In `pg_dump` and `pg_dumpall` | No (*measured*) | No |
| In base backups and physical standbys | Yes | Yes |
| Readable by a superuser | Yes | Yes |

A plain table leaks the key in two ways. Both were measured, and both have a fix:

| Leak | Fix |
| --- | --- |
| A role with `pg_read_all_data` can read the table, even after `REVOKE`. | Enable row-level security with no policies. The role then sees no rows (*measured*). |
| A `FOR ALL TABLES` publication sends the key to logical subscribers. | Insert with `HEAP_INSERT_NO_LOGICAL`, and set `REPLICA IDENTITY NOTHING`. Neither the key nor the table name then appears in the stream (*measured*). |

The second fix also keeps a subscriber that lacks the table from failing. The other
configuration tables use the same write path. A side effect is that SQL `DELETE` on
these tables fails while such a publication exists, so `pg_connect_deny()` must
delete through C. With a `FOR ALL TABLES` publication, every function works, and
`test_decoding` shows no key, peer, or gateway (*measured*, supervisor test
`sql_logical`). A delete still reaches the stream as a row without data, which names
the table.

What remains: whoever holds a base backup holds the key. That is also true of the
data itself. `pg_connect_rotate_key()` limits the damage. The key only joins the
network; it doesn't log in to PostgreSQL or to Datum.

## A restored copy must not take over the network

Connect gives the session to the newest client with a key, and the older server
parks. A copy restored from a backup would therefore take production offline.

PostgreSQL can't tell a failover, where the new server should take over, from a
restored copy, which shouldn't. Two settings in `postgresql.conf` let the
administrator say which one applies. `pg_connect.autostart` decides what happens
when the server starts or is promoted:

| `pg_connect.autostart` | The tunnel starts by itself |
| --- | --- |
| `same_server` (default) | Only on the server where `pg_connect_start()` was last run |
| `always` | On any server with this data, including a promoted standby and a restored copy |
| `off` | Never; run `pg_connect_start()` after each server start |

`pg_connect.instance` is optional and decides what "same server" means:

- **Empty (default):** the same timeline. Promotion and point-in-time restore change
  the timeline, and a crash restart doesn't (*measured*).
- **Set:** the same `pg_connect.instance` value. Give a primary and its standbys one
  value, and a restored copy another. Keep it out of files that are copied with the
  data, such as `postgresql.auto.conf`; a value on the server command line works.

`pg_connect_start()` records both the timeline and the instance value.

| Event | `same_server`, no instance | `same_server`, with instance | `always` |
| --- | --- | --- | --- |
| Restart or crash | Starts | Starts | Starts |
| Failover to a standby | Held | Starts | Starts |
| Point-in-time restore | Held | Held | Starts, and takes over |
| Copy of the disk, started without recovery | **Starts, and takes over** (*measured*: same timeline) | Held | Starts, and takes over |

The "with instance" column assumes that the restored copy has a different value.

When the tunnel is held, the log and a SQL function say why, and
`pg_connect_start()` resumes it on this server. There is no setting to take a
session back after another server took it: both servers would then take turns
forever (*measured*). `pg_connect.enabled = off` still keeps the worker from
starting at all.

## How settings reach the helper

Today the helper reads files named on its command line. The key must not go on a
command line or in the environment, where other processes can read it.

- The worker passes a second socket, fd 4, and sends the whole configuration over it:
  the key, the gateway, the policy, and the limits. This changes the
  [helper contract](../helper-contract.md), so the launch word becomes
  `pgc-supervised-v2`.
- A policy or limit change is sent to the running helper, which applies it as it
  does a policy reload today. Sessions that are still allowed stay open.
- A change to the key or the gateway restarts the helper. PostgreSQL keeps running.
- The SQL functions wake the worker at commit. A rollback changes nothing.
- The helper path defaults to the directory of the PostgreSQL programs.

## Peers and `pg_hba.conf`

`pg_connect_allow()` assigns a loopback address to each rule, from `127.0.1.17`
upward, and never hands out the same address twice: a `pg_hba.conf` rule left over
for a denied peer must not admit a new one. A stored counter records the next
address. An explicit `source` reuses an address on purpose. An administrator who can't edit `pg_hba.conf` relies on its existing rules.
Many servers trust `127.0.0.1/32`, so the helper already refuses that address as a
source. Other loopback addresses reach the server's general password rule.

A general `host` rule doesn't require TLS. The tunnel ends at the Connect gateway,
so a peer without TLS would expose its traffic there. In this mode the helper
therefore checks the first bytes from each peer and refuses a session that doesn't
start TLS. `pg_connect_configure(require_tls => false)` turns this off.

## Privileges

The functions are revoked from `PUBLIC`, and the tables have no grants. A superuser
can grant `EXECUTE` to an administrator role, which then manages the tunnel without
being a superuser. No function returns the private key. 0.3.0 keeps two choices for a superuser; see
[Run from SQL without a superuser](sql-admin.md).

## Steps

Each step is one pull request that leaves the extension working:

1. The fd 4 channel and live updates, still fed from the existing settings. Built.
2. The tables, the SQL functions, and the worker's database connection. Built; see
   below.
   - Step 2b: a short-lived reader worker. Built; see below. The supervisor stops
     connecting to a database: on a change it starts a dynamic background worker
     that reads the tables, passes the setup back through shared memory, and exits.
     Then `DROP DATABASE` and `CREATE DATABASE ... TEMPLATE` work on
     `pg_connect.database`, a missing database is a status rather than a worker that
     restarts every second, and no reading error can reach the supervisor.
3. `pg_connect.autostart` and `pg_connect.instance`, the TLS check, and `register` output as SQL.
   - Step 3a: `pg_connect.autostart` and `pg_connect.instance`. Built; see below.
   - Steps 3b and 3c: the TLS check and `register` output as SQL. Built; see below.
4. The guides, with SQL as the main path. Built: the guides set up with SQL, and
   describe a setup in `postgresql.conf` as the alternative. `test/container/run.sh`
   follows the SQL steps of the container guide on PostgreSQL 15 to 19.

## Built in step 2

- The worker connected to `pg_connect.database` only when no tunnel setting is in
  `postgresql.conf`, and stayed connected. That blocked `DROP DATABASE` and `CREATE
  DATABASE ... TEMPLATE` on that database, and a missing database made the worker
  exit with FATAL and restart every second. Step 2b removes the connection.
- The worker reads both tables in a transaction of its own, with one snapshot, and
  never waits for a lock. A reading error is logged and leaves the helper running.
- The helper makes the key (`keygen --key-file -`), so the extension needs no
  cryptography code. The key reaches the server through a pipe.
- A replaced helper gets SIGINT and drains for at most 1 second. Stopping the tunnel
  still drains for `drain_timeout_ms`.
- `CREATE`, `ALTER` and `DROP EXTENSION` of any extension wake the worker. Reading the
  setup again is cheap, and the hook can't always tell which extension it is.
- Against Datum Connect (PostgreSQL 18, 2026-12-17), a server set up only with the
  functions was ready 1.8 s after `pg_connect_start()`, and the first query through
  the tunnel succeeded 1.9 s later. `pg_connect_deny()` and `pg_connect_allow()` took
  effect within a second without a new helper (*measured*, `test/live/run.sh` stage Q).
- The flags that tell the worker about a change follow savepoints: a rolled-back
  `pg_connect_start()` doesn't unpark, and a rolled-back `pg_connect_stop()` doesn't
  cancel an earlier start.

## Built in step 2b

- The worker holds no database connection. After each change it starts a dynamic
  background worker that connects to `pg_connect.database`, reads both tables with
  one snapshot, sends the setup through a `shm_mq` in a dynamic shared memory
  segment, and exits. The worker never runs a transaction, and reading errors stay in
  the reader.
- A reader that can't connect still says why. An error context callback records the
  SQLSTATE of each error in the segment, and the worker reads it once the reader has
  stopped. PostgreSQL runs context callbacks for every error whatever the log
  settings, so `log_min_messages = panic` doesn't hide a missing database. The
  message text comes from `emit_log_hook`, which runs only for logged messages.
- A reload reads the setup again at once, and so does any change, even while a
  failed read waits to retry.
- A reader that can't get shared memory leaves the supervisor and the helper
  running, and is tried again like any failed read.
- A missing database stops the tunnel with the status `no_database`, and nothing is
  retried until something wakes the worker. `CREATE`, `ALTER` and `DROP DATABASE`
  wake it, as `CREATE EXTENSION` and a reload already did.
- Any other failure keeps the setup already read, and the helper runs on it. The
  read is tried again after 1 second, doubling up to 30.
- A reader is short-lived and needs a `max_worker_processes` slot. While
  it runs, `DROP DATABASE` waits for it, as for any session.

## Built in step 3a

- `pg_connect_start()` stores the timeline (`GetWALInsertionTimeLine()`),
  `pg_connect.instance` and a boot value in three new columns of
  `pgconnect.settings`. The reader sends them, and this server's timeline, to the
  worker, which decides.
- Every test reads what the setup itself recorded. A first version also let any
  `pg_connect_start()` since the server started count, from a counter in shared
  memory. That let one setup authorize another: a setup database saved under
  another name and renamed back after a start in a new one started by itself on the
  wrong server (*measured* in a review, local test provider, PostgreSQL 19).
- With `off`, the boot value decides: a random 64-bit number that shared memory gets
  each time it is set up, so a restart and a crash restart both change it.
- The worker formats a held reason into a static buffer. It asks every 200 ms while
  the tunnel is idle, and an allocation each time would grow the worker's memory for
  as long as a copy stays held.
- Both settings apply on reload. The status `held` names the timelines or the
  instance values, and the log says it once per reason.
- Archive recovery with nothing to restore ends on a new timeline, as a
  point-in-time restore does: the tunnel was held, and `pg_connect_start()` moved
  it (*measured*, local test provider, PostgreSQL 15-19). A failover was not tested
  with a real standby; it changes the timeline the same way.

## Built in steps 3b and 3c

- The helper setting `require-tls` (contract section 1) is live. The worker sends it
  only for a SQL setup, `on` unless `pg_connect_configure(require_tls => false)`.
  Files setups and `run` default to `off`, as before.
- PostgreSQL clients open a session in one of four ways before any startup
  message. The helper allows an `SSLRequest` that the server accepts, a TLS
  ClientHello (direct TLS, PostgreSQL 17+), and a `CancelRequest`. It answers a
  `GSSENCRequest` with `N` itself, so that a client with a GSSAPI credential and the
  default `gssencmode=prefer` asks for TLS next instead of failing.
- The server's answer matters: with `ssl = off` it answers `N`, and a client with
  `sslmode=prefer`, the libpq default, would send its startup message in clear
  text next. The helper doesn't pass the `N` on. It answers the `SSLRequest` with
  an `ErrorResponse` itself (*measured*: libpq 15 and 19 with `sslmode=prefer` stop
  at `server sent an error response during SSL exchange`, send nothing more and
  don't retry, against a local test server). libpq doesn't show the text of an
  error received during TLS negotiation, so the reason is in the helper's log.
- The policy table and `require-tls` are one value: a reload publishes both
  together, and each session takes the check from the table it was admitted under.
  Turning the check on closes every session admitted while it was off, even one
  with TLS: the helper didn't look at it. An earlier draft
  set the two one after the other, which let a peer admitted by the new rules run
  under the old setting for a moment.
- The check can't keep a client from sending in clear text. With
  `sslmode=disable`, the startup message (user name, database, application name)
  passes the gateway before the refusal.
- A refused client gets an `ErrorResponse` with SQLSTATE `28000`, the code
  `pg_hba.conf` uses for a connection without encryption. The helper reads the
  client's message first, so that closing doesn't reset the connection and lose the
  error (*measured*: psql shows it, local test provider, PostgreSQL 18).
- A refusal isn't counted in `PGCS0001`: word 27 is the last reserved word, and a
  worker refuses a packet where it isn't 0. The log line is the record, as for the
  OAuth counters.
- `pg_connect_configure()` keeps a value for each `NULL` argument, so that
  `require_tls` changes alone.
- `register --public-key` without `--key-file` prints
  `SELECT pg_connect_configure(authority => ..., vpc => ...);` with comments, and
  refuses `--conf-out`.

## Not in this design

- Moving the helper into the server process. A crash there would restart the whole
  cluster, because PostgreSQL resets every backend after a worker crash.
- Waking a server that is stopped. The tunnel is an outbound connection, so a
  stopped server is off the network.
