# Operations

[Documentation](README.md) · [Project overview](../README.md)

This guide shows you how to check a running server, interpret logs and exit codes,
change the policy, rotate the key, and cut off a peer. It also lists known Connect
behavior. Keep keys, tokens, and passwords out of incident notes.

## Check the server

As a superuser, or a role you granted `EXECUTE` on the two functions
([installation](install.md#check-readiness)):

```sql
SELECT pg_connect_ready();
SELECT generation, stale, state, transport, address, reconnects,
       sessions_open, refused_no_policy, backend_dial_failures
FROM pg_connect_stats();
```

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
2. Run `SELECT pg_reload_conf();`. The log shows `event=unparked cause=reload`.
   A server restart also works.

**Restart the helper by hand.** Send SIGINT to the worker. This resets all
tunnelled sessions:

```sh
sudo kill -INT "$(pgrep -f 'pg_connect supervisor')"
```

Don't send SIGKILL to the worker. The postmaster treats that as a crash and
restarts the whole cluster.

## Change the policy

Edit the policy file, then:

```sql
SELECT pg_reload_conf();
```

- The helper loads the new file atomically: `policy_generation` goes up and the
  log says `policy reloaded`.
- A broken file keeps the old rules and logs
  `policy reload failed; keeping the old table and limits`.
- Live sessions whose peer no longer maps to the same loopback source are reset
  (`sessions_closed_policy_reload`). Other sessions continue.
- A peer matches its longest prefix. Removing a narrow rule doesn't cut a peer
  off while a broader rule still covers it.
  - If the broader rule has the same loopback source, the session continues.
  - If it has a different source, the session is reset, but the peer can
    reconnect under that rule.
- A session that continues now counts against the rule its peer matches. If
  that rule is already at `max_connections_per_peer`, existing sessions stay,
  and new ones are refused until the count drops.

## Change other settings

Change the setting in `postgresql.conf` or with `ALTER SYSTEM`, and run
`SELECT pg_reload_conf();`. Only `enabled` and `helper_path` need a server restart. Some
settings restart the helper, which disconnects tunnelled sessions;
[Configuration](configuration.md#apply-a-change) lists which.

The helper reads the key and CA files only when it starts. If you replace one of them
under the same name, [restart the helper](#exit-codes-and-what-the-supervisor-does).

## Rotate the key

`register` refuses to change the key of an existing Connector, so a new key
means replacing the Connector. The old key stops working when you delete its
Connector, so plan a short outage.

1. Remove the device. This deletes its Connector, binding, and DNS record:

   ```sh
   pg-connect-helper unregister --project my-project --name db1 \
       --credentials-file /var/lib/postgresql/datum.json
   ```

2. As the PostgreSQL OS user, register again with a new key file. If the device had
   a DNS name, include `--dns-name`:

   ```sh
   pg-connect-helper register --project my-project --name db1 \
       --credentials-file /var/lib/postgresql/datum.json \
       --key-file /var/lib/postgresql/pg-connect-2.key \
       --conf-out /etc/postgresql/pg-connect.conf
   ```

   The new device can get a different address. Check the `Ready` line.
3. Restart PostgreSQL, because `key_file` changed.
4. Compare the address `register` prints with the old one. If it changed,
   pass `--dns-name` again so the record follows it, or update the clients'
   `hostaddr`.
5. Delete the old key file.

The full sequence hasn't been tested with a new key. In a test on 2026-12-16 with
the same key, `register` recreated a deleted Connector and the binding kept its
address.

To move to a new device instead, register with a new `--name`. That gives a new
address, and you can switch clients over before you delete the old device.

Re-run `register` if the gateway changes, because `authority` and `vpc` come
from the binding.

## Cut off a peer

- **At once, at the database:** make sure **no** rule covers the peer, then
  reload. The helper matches the longest prefix, so removing the peer's own
  rule isn't enough while a broader one (such as the network's `/48`) still
  covers it.
  1. Find every rule whose prefix contains the peer's address. The helper logs
     sessions as `msg=session peer=ADDRESS source=...`.
  2. Remove them. Where a broader rule must stay for other peers, replace it
     with narrower rules for those peers only.
  3. Run `SELECT pg_reload_conf();`. Check that `policy_generation` in
     `pg_connect_stats()` went up, and that the log says `policy reloaded`.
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
