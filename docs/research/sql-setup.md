# Design: set up pg-connect from SQL

[Research notes](README.md) · [Documentation](../README.md)

Status: proposed on 2026-12-17. Nothing here is built yet. Statements marked
*measured* were tested on PostgreSQL 15 and 19 with a small test extension.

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
`postgres`). The existing file settings keep working and take precedence.

## Where the device key lives

Recommendation: in a table that the extension owns, written only by C functions.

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
delete through C. That path isn't tested yet.

What remains: whoever holds a base backup holds the key. That is also true of the
data itself. `pg_connect_rotate_key()` limits the damage. The key only joins the
network; it doesn't log in to PostgreSQL or to Datum.

## A restored copy must not take over the network

Connect gives the session to the newest client with a key, and the older server
parks. A copy restored from a backup would therefore take production offline.

`pg_connect_start()` records the cluster's timeline. If the current timeline
differs, the worker doesn't start the helper, and logs how to continue. Promotion
changes the timeline, and a crash restart doesn't (*measured*).

| Event | Timeline | Result |
| --- | --- | --- |
| Restart or crash | Same | The tunnel starts |
| Point-in-time restore | New | Held until `pg_connect_start()` |
| Failover to a standby | New | Held, unless `pg_connect.start_after_promotion = on` |
| Copy of the disk, started without recovery | Same (*measured*) | **Not detected** |

PostgreSQL can't tell a failover from a restore, so the safe choice is the default.
The last row is a known gap. It needs a warning in the documentation, and possibly
a refusal on the Connect side.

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
upward. An administrator who can't edit `pg_hba.conf` relies on its existing rules.
Many servers trust `127.0.0.1/32`, so the helper already refuses that address as a
source. Other loopback addresses reach the server's general password rule.

A general `host` rule doesn't require TLS. The tunnel ends at the Connect gateway,
so a peer without TLS would expose its traffic there. In this mode the helper
therefore checks the first bytes from each peer and refuses a session that doesn't
start TLS. `pg_connect_configure(require_tls => false)` turns this off.

## Privileges

The functions are revoked from `PUBLIC`, and the tables have no grants. A superuser
can grant `EXECUTE` to an administrator role, which then manages the tunnel without
being a superuser. No function returns the private key.

## Steps

Each step is one pull request that leaves the extension working:

1. The fd 4 channel and live updates, still fed from the existing settings.
2. The tables, the SQL functions, and the worker's database connection.
3. The timeline check, the TLS check, and `register` output as SQL.
4. The guides, with SQL as the main path.

## Not in this design

- Moving the helper into the server process. A crash there would restart the whole
  cluster, because PostgreSQL resets every backend after a worker crash.
- Waking a server that is stopped. The tunnel is an outbound connection, so a
  stopped server is off the network.
