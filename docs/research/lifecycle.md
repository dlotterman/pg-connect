# Lifecycle events

[Research notes](README.md) · [Documentation](../README.md)

These are results from December 19, 2026, of running a server through the events
that a platform runs it through: restarts, crashes, a frozen host, standbys,
copies, restores, a major upgrade, setting changes, and a helper from an older
release. Every tunnel ran against the local test provider
(`helper/test/harness`), not against Datum Connect. The script is
[`test/lifecycle/run.sh`](../../test/lifecycle/README.md).

## What ran

| | |
| --- | --- |
| Host | Linux 6.12.115, x86_64, 16 CPUs, rootless Podman. Other test suites ran on the same host, so times vary between runs. |
| PostgreSQL | 18.7 from the official image. 17.12 as the old version for `pg_upgrade`. |
| pg-connect | 0.3.0 from the development branch, before its release. Set up from SQL, `autostart = same_server`, the TLS check on. |
| Confinement | `seccomp`, Landlock files and TCP (Landlock ABI 6), no new privileges, not dumpable |
| Provider | The local test provider only. Like Datum Connect, it gives the session to the newest client with the key and ends the older one. |

The primary listened on port 5432. A standby, a copy, or a restore ran next to it
on port 5433, in the same network namespace. A client opened sessions through the
tunnel with `sslmode=verify-full`, and directly over loopback. The port that
answered through the tunnel showed which server held it, and the provider's count
of admitted sessions showed every helper that joined.

Times marked *log* come from the server log, to the millisecond. The other times
come from polling with `podman exec` and include up to a few tenths of a second
of polling.

## Results

The table shows the last of five full runs; ranges cover all of them where they
differ. The first four found two bugs in the worker, which were fixed before the
fifth; the sections below describe them. In the fifth run, and in two more runs of
the freeze cases alone, every check passed except the long freeze, which comes from
the test provider's timeouts.

| Event | What happened | Time | Effect on PostgreSQL |
| --- | --- | --- | --- |
| Restart (`podman restart`) | The tunnel came back by itself: `sql/ready`. | 0.23 s from the postmaster start to `listener_ready` (*log*); 1.5 s from the command | The restart only |
| Helper killed with SIGKILL | The worker logged `helper_exit signal=9`, started a new helper 1 s later (the first backoff step), and was ready 0.2 s after that. The helper's `oom_score_adj` was 1000; a backend's was 0. | 1.5 s from the kill to `listener_ready` (*log*) | None. The postmaster didn't restart, and a direct session stayed open. A tunnelled session's backend ended at its next write. |
| Backend killed with SIGKILL | The postmaster ran its crash restart. The old helper was gone within 1.1 s, and a new one started after recovery. | 1.2 s from the kill to `listener_ready` (*log*) | A normal crash restart: every session ended. |
| Postmaster killed with SIGKILL | The container stopped and took the helper with it. On the next start, crash recovery ran and the tunnel started by itself. | 0.70 s from the postmaster start to `listener_ready` (*log*); 1.8 s from `podman start` | Crash recovery |
| Supervisor stopped for 5 s (SIGSTOP) | In the first runs, **the worker lost the helper's status** and didn't recover, while the helper kept serving the tunnel. After the fix, the worker dropped the 3 stale packets and kept the same helper. See [A stall of 3 seconds lost the status](#a-stall-of-3-seconds-lost-the-status). | Status back with the next sample, about 1 s after SIGCONT | None |
| Server frozen for about 16 s (SIGSTOP to every process: the script sleeps 10 s after three passes that take about 6 s) | The same helper and QUIC connection carried on. A tunnelled session open across the freeze finished normally in 6 of 7 runs. In the other, with two more test suites loading the host, the provider had dropped the connection; see [A long freeze ends open sessions](#a-long-freeze-ends-open-sessions). | 1.7 to 2.1 s from SIGCONT to a new tunnelled session | None |
| Server frozen for about 36 s | The helper reconnected 31 s after SIGCONT. A tunnelled session open across the freeze ended 22 s after SIGCONT. See [A long freeze ends open sessions](#a-long-freeze-ends-open-sessions). | 34 s from SIGCONT to a new tunnelled session | None |
| Streaming standby (`pg_basebackup -R`) | No worker runs on a standby: `not_running`. No helper, no new session at the provider. The primary kept the tunnel. | — | None |
| Standby promoted (primary stopped) | `held`: `pg_connect_start()` last ran on timeline 1, and the server is on timeline 2. `pg_connect_start()` on it brought the tunnel up with the same key. | `held` 0.8 s after `pg_promote()`; ready 1.5 s after `pg_connect_start()` | None |
| Old primary started again after the promotion | It started the tunnel by itself and took it; the promoted standby parked. See [An old primary takes the tunnel back](#an-old-primary-takes-the-tunnel-back). | — | None |
| Copy started without recovery, another `pg_connect.instance` | `held`. The primary kept the tunnel: same generation, no park. | — | None |
| Copy started without recovery, no `instance` on either | The copy started the tunnel and took it; the primary parked (exit 4). See [Copies on the same timeline take the tunnel](#copies-on-the-same-timeline-take-the-tunnel). | Copy ready 10.9 s after its container started; the primary ready 2.4 s after `pg_connect_start()` | None |
| Point-in-time restore to a restore point | Recovery stopped at the target and promoted to timeline 2: `held`. The primary kept the tunnel. | `held` 7.6 s after the container started | None |
| `pg_upgrade` 17 to 18 | The upgrade succeeded. The key, the peers and the extension (0.3.0) survived. The upgraded server stayed on timeline 1, so the tunnel started by itself. In the first runs, **`pg_upgrade`'s own server starts ran the helper twice**; after the fix, they ran none. See [pg_upgrade started the helper](#pg_upgrade-started-the-helper). | `pg_upgrade` 2.7 s; the upgraded server ready 8.5 s after `pg_ctl start` (2.8 to 3.1 s in other runs) | None |
| `pg_connect.max_connections` changed live | The memory limit followed: 104 MiB at 16, 2,624 MiB at 1,024, 224 MiB at the default 64. Same helper throughout. | The next sample after the reload: 0.8 to 4.5 s by polling | None |
| `pg_connect_stop()`, then a restart, then `pg_connect_start()` | The helper stopped. The tunnel stayed stopped across a server restart, and started again with `pg_connect_start()`. | 2.0 to 3.2 s to no helper; 1.1 to 4.2 s to ready | None |
| Server stop and start (suspend and resume) | The helper drained and was reaped at shutdown. After the start, the tunnel started by itself. | Stop 0.6 to 4.2 s; 0.22 s from the postmaster start to `listener_ready` (*log*); 1.1 s from `podman start` to ready | The stop and start only |
| The 0.2.0 helper under this worker | The worker rejected its first status packet (232 bytes, `bad_length`) and closed the status channel. The helper ran and served peers. `pg_connect_status()` said `starting`; after the fix, its detail names the rejection. See [An older helper runs without status](#an-older-helper-runs-without-status). | — | None |

## A stall of 3 seconds lost the status

This was a bug in the worker, fixed before the 0.3.0 release.

The helper sends a status packet every second. The worker rejected a packet that
was more than 3 seconds old (`time_too_old`), and on any rejected packet it closed
the status channel. When the worker wasn't scheduled for more than 3 seconds, the
packets that waited in the socket were old when it read them, so it closed the
channel:

```
pg_connect lifecycle event=status_unavailable generation=... received_bytes=296 reason=time_too_old
```

After that, `pg_connect_ready()` was false, `pg_connect_stats()` and
`pg_connect_resources()` were NULL, and `pg_connect_status()` said `starting` with no
detail, until the next new helper. The helper kept serving the tunnel, so
monitoring that relied on `pg_connect_ready()` reported a working tunnel as down.

A 5-second stall of the worker alone lost the status in every run. A freeze of the
whole server lost it in 3 of 11 freezes: a packet that the helper sent before the
freeze was still in the socket when the worker stopped. A host under memory
pressure, a CPU limit, or a paused virtual machine can stall a process this long.

A stale packet is old data, not a broken contract. The worker now drops it, keeps
the channel open, and logs `status_dropped` and then `status_resumed dropped=N`
at the next fresh packet. After a rejection for any other reason,
`pg_connect_status()` names the reason in `detail`. With the fix, the same helper
kept its status through the 5-second stall and both freezes.

## A long freeze ends open sessions

This is a finding with the test provider; it wasn't measured against Datum Connect.

The helper sends a QUIC keepalive every 10 seconds, and the provider drops a
connection after 30 seconds without a packet. A freeze survives when the time from
the helper's last packet to the end of the freeze stays under 30 seconds: up to
10 seconds of keepalive interval plus the freeze itself.

After a freeze of about 16 seconds, the helper's QUIC connection carried on and a
session open across the freeze finished normally, in 6 of 7 runs. In the seventh,
two more test suites were loading the host, and the provider had dropped the
connection: the helper found out 33 seconds after SIGCONT, and the open session
ended. After a freeze of about 36 seconds:

| After SIGCONT | What happened |
| --- | --- |
| 22 s | The helper closed the open session: its TCP keepalive (`keepalive_ms` 5 s, three probes) got no answer. |
| 31 s | The helper's QUIC connection timed out: `tunnel down ... no recent network activity`. |
| 32 s | The tunnel was up again, with the same address. |
| 34 s | A new session through the tunnel worked. |

The provider's QUIC idle timeout is 30 seconds, so it dropped the connection during
the freeze. The helper's own idle timer started again when it resumed. The test
provider doesn't answer packets for a connection it has dropped, so the helper
waited a full 30 seconds. A gateway that answers with a stateless reset would cut
that wait. The helper could also notice its own pause, as a jump in the monotonic
clock, and check the tunnel at once.

## pg_upgrade started the helper

This was a bug in the worker, fixed before the 0.3.0 release.

`pg_upgrade` starts each server in binary upgrade mode (`-b`), with the server's
`postgresql.conf`. The worker started in that mode too. In this run it started a
helper twice, and each helper joined the network with the device key:

- In the old server's start, which checks and dumps the schema.
- In the new server's last start, after the restore.

The provider counted two more sessions. On the server that holds the tunnel, this
moved the tunnel to the upgrade for a moment. When `pg_upgrade` runs on a copy, for
example to keep the old server as a fallback, the copy took the tunnel from the
running server, which parked.

The worker now doesn't register in binary upgrade mode, and logs
`event=start_skipped reason=binary_upgrade`. With the fix, `pg_upgrade` started no
helper, and the upgraded server started the tunnel by itself.

## Copies on the same timeline take the tunnel

This is the documented behavior; the run confirms it.

A copy of the data directory that starts without recovery stays on the timeline
where `pg_connect_start()` ran. With `pg_connect.instance` empty on both servers,
the copy starts the tunnel by itself. The provider gives the session to the copy,
and the original server parks with exit code 4 until someone runs
`pg_connect_start()` on it.

A platform that copies data directories, for clones, branches, or test copies, must
set `pg_connect.instance` to a different value on each server. Set it where a copy
doesn't inherit it, such as the server command line. With another `instance`, the
copy was `held` and the original server didn't notice.

Setting `instance` on a running server holds its running tunnel at once: the
worker logs `event=tunnel_stopping reason=held`, and the tunnel stays down until
`pg_connect_start()` runs. The worker does this by design. The
[configuration guide](../configuration.md#restored-copies-and-failover) now says so:
to add an `instance` to running servers, run `pg_connect_start()` on each right
after.

## An old primary takes the tunnel back

This is the designed behavior, and it needs fencing.

After the promotion and `pg_connect_start()` on the new primary, the old primary
was started again. Its own copy of the setup still said timeline 1, and it was on
timeline 1, so it started the tunnel by itself. The provider gave it the session,
and the new primary parked. A shared `instance` on the primary and its standbys
would do the same. Stop an old primary from starting, as for any failover.

## An older helper runs without status

The 0.2.0 helper accepted this worker's settings, joined the network and served
peers. Its status packet has the older format (`PGCS0001`, 232 bytes), so the worker
logged `status_unavailable reason=bad_length` and closed the channel.
`pg_connect_ready()` stayed false, and the helper didn't restart. In the first runs,
`pg_connect_status()` said `starting` with no detail. It now says the status was
rejected (`bad_length`) and to check that the helper and the extension are the
same version.
The [changelog](../../CHANGELOG.md) says to install the extension and the helper
of one version together.

## What the test provider doesn't show

- When the helper dies, the test provider keeps the client's side of a tunnelled
  session open, so the client saw no error within 20 seconds. On the server, the
  session's backend ended at its next write.
- The provider's timeouts are the QUIC library's defaults, not Datum Connect's.

## How to repeat it

Build the helper, the harness, and the supervisor images, then run every case:

```sh
helper/fetch-deps.sh && helper/scripts/build.sh
test/supervisor/run_matrix.sh 17 18
test/lifecycle/run.sh
```

A full run takes about 9 minutes. The output is in
`test/lifecycle/work/lifecycle.out`, with each server's log next to it. See
[test/lifecycle/README.md](../../test/lifecycle/README.md) for the cases and
settings.
