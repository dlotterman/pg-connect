# Operations

[Documentation](README.md) · [Project overview](../README.md)

This guide shows you how to check a running server, interpret logs and exit codes,
change the admitted peers, rotate the key, and cut off a peer. Each task shows the
SQL setup first, and then the change for a
[setup in postgresql.conf](configuration.md#set-up-in-postgresqlconf). It also lists known Connect
behavior. Keep keys, tokens, and passwords out of incident notes.

## Check the server

As a superuser, or a role you granted `EXECUTE` on the functions
([installation](install.md#check-readiness)):

```sql
SELECT * FROM pg_connect_status();
SELECT pg_connect_ready();
SELECT generation, stale, state, transport, address, reconnects,
       sessions_open, refused_no_policy, backend_dial_failures
FROM pg_connect_stats();
```

- `pg_connect_status()` says what the worker is doing and why: for example
  `ready`, `stopped`, `held`, or `not_configured`.
  [Configuration](configuration.md#status-functions) lists the states.
- `pg_connect_ready()` is true once the current helper has sent `S` then `R`:
  it is up and serves its address. It is not re-checked after that. A helper
  exit or restart clears it.
- `pg_connect_stats()` returns one row. Without a sample from the current
  helper, every column is NULL except `stale`, which is true. That is normal for
  a moment after a start, and while the worker is parked.
- `stale = true` means no packet for more than 3 seconds. The last values stay
  visible, but they are old.
- Counters start again at each new `generation`. Do not subtract values across
  generations.

| Column | Meaning |
| --- | --- |
| `generation`, `observed_at` | The helper start this sample belongs to, and when it arrived |
| `stale` | No packet for more than 3 seconds |
| `sequence` | Packet number within the generation |
| `state` | `connecting`, `up`, `fallback` (over HTTP/2 after HTTP/3 failed), `down`, `revoked` |
| `transport` | `none`, `h3`, `h2` |
| `reconnects` | Tunnel reconnects within this generation |
| `tunnel_packets_in`, `tunnel_packets_out`, `tunnel_bytes_in`, `tunnel_bytes_out` | Traffic through the tunnel |
| `tunnel_packets_dropped` | Packets the tunnel dropped (outside the assigned prefix) |
| `listener_bound`, `address` | Whether the helper serves an address, and which. It stays bound while the tunnel is down |
| `sessions_open`, `sessions_accepted` | Open sessions now; sessions that completed the handshake. These count connections, not logins |
| `refused_no_policy` | SYNs refused because the source matched no policy rule |
| `refused_global_limit`, `refused_peer_limit`, `refused_pending_limit` | SYNs refused by `max_connections`, `max_connections_per_peer`, `max_pending` |
| `backend_dial_failures` | Connections to PostgreSQL that failed |
| `bytes_peer_to_backend`, `bytes_backend_to_peer` | Bytes copied each way |
| `sessions_closed_policy_reload`, `sessions_closed_address_change` | Sessions the helper reset on a policy reload or address change |
| `policy_generation`, `policy_rules` | Policy loads so far (1 after start), and rules in the current policy |
| `setup_latency_ms` | How long the last tunnel setup took |

## Logs

Everything goes to the PostgreSQL server log: the worker's lines and the
helper's stderr.

The worker logs `pg_connect lifecycle event=...`:

| Event | Meaning |
| --- | --- |
| `child_forked`, `helper_entered`, `listener_ready` | A start: forked, sent `S`, sent `R` |
| `start_refused reason=...` | A check failed before the fork; the message says which file or setting |
| `helper_exit ... exit_code=N reason=...` | The helper exited; see the next section |
| `helper_startup_unconfirmed` | The helper exited before it sent `S`; often a wrong binary |
| `status_unavailable` | A bad status packet; the worker closes the channel |
| `parked`, `unparked` | See [parking](#exit-codes-and-what-the-supervisor-does) |
| `reload_forwarded` | `pg_reload_conf()` sent the settings to the running helper |
| `reload_restart` | The new settings need a new helper; the worker restarts it |
| `reload_refused reason=...` | The worker's [checks](configuration.md#apply-a-change) failed; the helper keeps its old settings |
| `helper_stopping`, `helper_term_timeout` | Shutdown, and a helper that needed SIGKILL |

Useful helper lines:

- `tunnel up ... address=...`: the tunnel is up on that address.
- `msg=session peer=... source=...`: a peer connected, and the loopback source
  it got.
- `refused at SYN: peer matches no policy rule`: a refused peer.
- `policy reloaded`, or `policy reload failed; keeping the old table and limits`.
- `credential refused and stays refused`, `session replaced by another client`:
  exits 3 and 4.

The helper never logs keys or tokens.

## Exit codes and what the supervisor does

| Code | `reason=` | Meaning | Supervisor |
| --- | --- | --- | --- |
| 0 | `clean_stop` | Stopped after SIGTERM | Nothing at shutdown; otherwise restart |
| 1 | `setup_failure` | Setup failed (netstack, runtime, a non-IPv6 address) | Restart with backoff |
| 2 | `bad_configuration` | Bad settings or files | Restart with backoff, logged as WARNING |
| 3 | `credential_revoked` | Connect refused the key twice | Restart with backoff |
| 4 | `session_replaced` | Another client took the session with the same key | **Park** |
| 5 | `netstack_died` | The helper's own TCP/IP stack failed | Restart with backoff |
| 6 | `sdk_client_ended` | The Connect client ended unexpectedly | Restart with backoff |

The backoff is 1, 2, 4, 8, 16, then 30 seconds, reset after 60 seconds alive.

**Parking.** After exit 4 the worker logs
`lifecycle event=parked reason=session_replaced` at WARNING and does not
restart the helper. `pg_connect_ready()` stays false. If the worker restarted the
helper, the two clients would take the session from each other indefinitely. To
resume:

1. Find and stop the other client that uses this key. Each key may have only
   one session.
2. Run `SELECT pg_connect_start();` or `SELECT pg_reload_conf();`. The log shows
   `event=unparked`. A server restart also works.

**Restart the helper by hand.** Send SIGINT to the worker. This resets all
tunnelled sessions:

```sh
sudo kill -INT "$(pgrep -f 'pg_connect supervisor')"
```

Don't send SIGKILL to the worker. The postmaster treats that as a crash and
restarts the whole cluster.

## Change the admitted peers

In a SQL setup, admit and remove prefixes in the database that
`pg_connect.database` names, as a superuser or a role you
[granted the functions](configuration.md#let-another-role-run-the-tunnel):

```sql
SELECT pg_connect_allow('fd12:3456:789a::7:0:0/96');   -- returns its loopback address
SELECT pg_connect_deny('fd12:3456:789a::/48');
SELECT * FROM pg_connect_peers();
```

In a setup in `postgresql.conf`, edit the policy file, and then run
`SELECT pg_reload_conf();`.

- The change applies when the transaction commits. The helper loads the new rules
  atomically: `policy_generation` in `pg_connect_stats()` goes up and the log says
  `policy reloaded`.
- A broken policy file keeps the old rules and logs
  `policy reload failed; keeping the old table and limits`.
- Live sessions whose peer no longer maps to the same loopback address are reset
  (`sessions_closed_policy_reload`). Other sessions continue.
- A peer matches its longest prefix. Removing a narrow prefix doesn't cut a peer
  off while a broader one still covers it.
  - If the broader prefix has the same loopback address, the session continues.
  - If it has a different address, the session is reset, but the peer can
    reconnect under that prefix.
- A session that continues now counts against the prefix its peer matches. If
  that prefix is already at `max_connections_per_peer`, existing sessions stay,
  and new ones are refused until the count drops.

## Change other settings

To change the gateway in a SQL setup, run the `pg_connect_configure()` statement that
`register` prints. This starts a new helper. To turn the TLS check off or on, run
`pg_connect_configure(require_tls => ...)`. The running helper applies that change.

For the other settings, change the setting in `postgresql.conf` or with
`ALTER SYSTEM`, and run `SELECT pg_reload_conf();`. Only `enabled` and `helper_path` need a server restart. Some
settings restart the helper, which disconnects tunnelled sessions;
[Configuration](configuration.md#apply-a-change) lists which.

The helper reads the key and CA files only when it starts. If you replace one of them
under the same name, [restart the helper](#exit-codes-and-what-the-supervisor-does).

To stop the tunnel in a SQL setup, run `SELECT pg_connect_stop();`. The tunnel stays
stopped across restarts until you run `pg_connect_start()`.

## Rotate the key

`register` refuses to change the key of an existing Connector, so a new key
means a new Connector. The worker runs one helper at a time, and switching to the
new key replaces it, so the tunnel's sessions end either way. Plan a short
interruption, and choose one of these:

- **Same device name.** The tunnel is down from the moment you remove the old
  device until the switch. The address can stay the same, and so can the DNS name.
- **New device name.** The tunnel is down only while the helper switches. The new
  device gets a new address, and the DNS name moves to it only after you remove the
  old device.

In a SQL setup:

1. Create the new key. The current key keeps working:

   ```sql
   SELECT pg_connect_rotate_key();   -- returns the new public key
   ```

2. If you keep the same name, remove the device. `unregister` deletes its
   Connector, binding, and DNS record, and the tunnel goes down:

   ```sh
   pg-connect-helper unregister --project my-project --name db1 \
       --credentials-file "$HOME/datum.json"
   ```

3. Register the new public key. Under the same name, include `--dns-name` if the
   device had one. Under a new name, leave it out: the old device's record still
   holds the name, and `register` refuses it.

   ```sh
   pg-connect-helper register --project my-project --name db1 \
       --credentials-file "$HOME/datum.json" \
       --public-key NEW_PUBLIC_KEY --dns-name db1
   ```

4. Switch to the new key, and run the statement that `register` printed. Run both
   in one transaction, so that one new helper starts with the new key and gateway:

   ```sql
   BEGIN;
   SELECT pg_connect_rotate_key(true);
   SELECT pg_connect_configure(authority => 'GATEWAY', vpc => 'NAMESPACE/NETWORK');
   COMMIT;
   ```

   Check that `pg_connect_status()` returns `ready`, and compare `address` in
   `pg_connect_stats()` with the old address. If it changed, update the clients'
   `hostaddr`.
5. Under a new name, remove the old device, and then register the new device again
   with `--dns-name` so the name follows the new address. Clients that use the name
   can't reach the database between the two commands, and they can keep the old
   address for up to 30 seconds, the record's TTL.

If you [registered from SQL](configuration.md#register-from-sql), do steps 3 and 4
with the SQL functions. Under a new name, print the objects for the new key with
`pg_connect_registration('db1-b', 'my-gateway', public_key => pg_connect_rotate_key())`
and apply them. Once the new binding is ready, run `pg_connect_rotate_key(true)` and
`pg_connect_configure_from()` with the new binding in one transaction.

Between steps 2 and 4, the gateway refuses the current key, so a helper that
reconnects exits with code 3 (`credential_revoked`) and the worker retries every 30
seconds. While a new key waits, `pg_connect_status()` says to run
`pg_connect_rotate_key(true)`.

To roll back before step 4, keep the current key: remove the new device with
`unregister`. If you already removed the old device in step 2, register the
current key again with `register --public-key` and the key from
`pg_connect_public_key()`. Step 4 deletes the old key, so after it you can only
rotate again.

In a setup in `postgresql.conf`, register with a new `--key-file` after step 2,
restart PostgreSQL because `key_file` changed, and then delete the old key file.

The supervisor and end-to-end tests cover `pg_connect_rotate_key()` against a local
test provider. The full sequence hasn't been tested against Datum Connect. In a test
on 2026-12-16 with the same key, `register` recreated a deleted Connector and the
binding kept its address.

Re-run `register` if the gateway changes, because `authority` and `vpc` come
from the binding.

## Cut off a peer

- **At once, at the database:** make sure **no** prefix covers the peer. The
  helper matches the longest prefix, so removing the peer's own prefix isn't
  enough while a broader one (such as the network's `/48`) still covers it.
  1. Find every prefix that contains the peer's address. The helper logs
     sessions as `msg=session peer=ADDRESS source=...`. In a SQL setup:

     ```sql
     SELECT * FROM pg_connect_peers() WHERE prefix >>= 'PEER_ADDRESS';
     ```

  2. Remove them with `pg_connect_deny()`, or from the policy file followed by
     `SELECT pg_reload_conf();`. Where a broader prefix must stay for other peers,
     replace it with narrower ones for those peers only, in the same transaction.
  3. Check that `policy_generation` in `pg_connect_stats()` went up, and that the
     log says `policy reloaded`.
  4. Check that the peer's sessions ended (`sessions_closed_policy_reload` went
     up), and that a new attempt is refused (`refused_no_policy` goes up and
     the log says `refused at SYN: peer matches no policy rule`).
- **On the network:** delete the peer's binding or Connector. Connect then ends
  the peer's tunnel. This took between 4 and 57 seconds in the tests on
  2026-12-16. After that, the helper ends the peer's sessions within about
  4 × `keepalive_ms` (20 seconds by default). Set
  `client_connection_check_interval` so that a backend that is busy in a query
  notices too. See [when a peer disappears](configuration.md#when-a-peer-disappears).

If the **database's own** Connector or binding goes away, the helper loses the
tunnel, exits with code 3, and is restarted every 30 seconds while Connect
refuses the key. When the Connector is back, the next start succeeds without
any action. In one test that took one backoff step.

## Known Connect behavior

These observations are from production on 2026-12-16. The causes aren't known.

- **A new binding can get no status for many minutes.** `register` logs this
  after 90 seconds and keeps waiting until `--timeout`. Deleting and recreating
  the binding later may help.
- **The first gateway is slow.** One took about 6 minutes to become ready.
- **A cleanly stopped client is refused for a while.** Reconnecting with the same
  key after a clean stop met `503` for 17 to 26 seconds. An abrupt restart
  was accepted at once.
- **One session per key.** A second client with the same key takes the session
  at once. If the loser is a pg-connect helper, it exits with code 4 and parks.
- **Revocation timing varies,** from 4 to 57 seconds.
- **An idle `connectd` tunnel may drop.** One test run saw an idle client
  tunnel drop after about 39 seconds; this is not confirmed. The pg-connect
  helper's sessions use TCP keepalive and were not affected.
- **Connect devices get no private DNS name by themselves.** Compute instances
  do (`<instance>.instances.datum.internal`). `register --dns-name` publishes
  one for the database. Record changes resolved within seconds in tests.

For the measurements, see [Findings from Datum Connect](research/connect-findings.md).
