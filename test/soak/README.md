# Soak test

[Tests](../README.md)

The soak test runs the real extension and helper for a day under light load that
changes on a schedule, and records every number the helper reports every 5 seconds.
The load is small; the point is that every dial goes up and comes back down many
times, so that a leak or a stuck counter shows as a trend instead of hiding in a
steady state.

It runs against the local test provider (`helper/test/harness`), not Datum Connect,
on PostgreSQL 18 by default, with the setup from SQL, the TLS check on and the
sandbox on.

## Run it

Build the helper and the supervisor image first, as for the end-to-end tests:

```sh
helper/fetch-deps.sh && helper/scripts/build.sh
test/supervisor/run_matrix.sh 18        # builds localhost/pgc-sup-pg18 on first use
```

A short rehearsal (about 30 minutes, three cycles):

```sh
SOAK_HOURS=0.5 SOAK_CYCLE_MINUTES=10 test/soak/run.sh
```

The full day, detached from the terminal:

```sh
nohup setsid test/soak/run.sh > /dev/null 2>&1 &
```

Output goes to `test/soak/work/<run>/`, and `test/soak/work/latest` points to the
newest run. While it runs, `samples.csv`, `loads.csv` and `events.csv` grow, and
`soak.out` logs each phase. At the end, `run.sh` writes `report.html` and
`summary.json`. To write the report for a run that is still going, or again:

```sh
python3 -I test/soak/report.py test/soak/work/latest
```

| Variable | Default | Meaning |
| --- | --- | --- |
| `SOAK_HOURS` | `24` | Length of the run |
| `SOAK_CYCLE_MINUTES` | `60` | Length of one cycle of phases |
| `PG_MAJOR` | `18` | PostgreSQL major version |
| `IMG` | `localhost/pgc-sup-pg<N>:oauth` | Image to run PostgreSQL in |
| `KEEP` | `0` | `1` keeps the containers after the run |

## What happens

Three peers on the test provider's network are allowed (A, B and C, each mapped to
its own loopback address) and one isn't (D). `pg_connect.max_connections` is 48 and
`max_connections_per_peer` is 32, so that pressure reaches both limits.

Each cycle runs these phases, as shares of the cycle:

| Phase | Share | Load |
| --- | --- | --- |
| steady | 20% | pgbench through peer A, 8 clients, at the day rate (TPC-B-like and select-only, 1:4) |
| churn | 10% | A new connection for each transaction through peer B, 15 per second; peer A at a third of the day rate |
| idle | 10% | Nothing. Sessions should drain to zero, and goroutines, descriptors and memory fall back. |
| bulk | 10% | `COPY` through peer C: 64 MiB out and 32 MiB in, repeated; peer A at half rate |
| pressure | 10% | 60 sessions held open across A, B and C (more than the global limit), a client that reads a 1.6 GB result slowly, and peer D knocking every 2 seconds |
| reconfigure | 10% | Peer B denied and allowed every 20 seconds while it churns; `max_connections` moved between 24 and 48 every minute, which moves the memory limit |
| disruption | 10% | The provider ends the tunnel session; then the provider is frozen (`SIGSTOP`) for 20 seconds, as a live migration or a network outage would |
| cooldown | 20% | Read-only load at half the day rate |

The day rate follows a half cosine from 20 transactions per second at the start and
end of the run up to 150 halfway. pgbench runs in chunks of 30 seconds (10 in the
disruption phase), so a disruption costs a chunk, not the run.

Rare events: at a quarter, half and three quarters of the run, the helper is killed
with `SIGKILL` during the disruption phase. One cycle after halfway, the device key
is rotated with `pg_connect_rotate_key()`, 40 seconds after the freeze starts, so that
the provider is awake to accept the new key. (A command sent to a frozen provider
waits in its socket and runs when it wakes, after the soak has given up on it. In
the first day-long run, that left the provider accepting only a key the server
hadn't switched to, and the next reconnect was refused.)

Every 5 seconds the soak records `pg_connect_stats()`, `pg_connect_resources()`,
`pg_connect_status()`, the backends in `pg_stat_activity`, and the kernel's view of
the helper from `/proc`: resident memory, peak memory, threads, descriptors and CPU
time. It also records the proportional memory of all PostgreSQL processes together.

## Checks

`report.py` exits 1 if a check fails:

| Check | Passes when |
| --- | --- |
| `memory_within_limit` | The helper's resident memory never exceeds its memory limit. |
| `self_report_matches_kernel` | The helper's own memory and descriptor counts agree with `/proc` (median within 5% and 2 descriptors). |
| `no_growth_at_rest` | In the idle phases, the last quarter of the run is no higher than the first: memory within 10% plus 8 MiB, goroutines within 10, descriptors and threads within 4. |
| `idle_drains_sessions` | Every idle phase reaches zero open sessions. |
| `planned_restarts_only` | The helper restarts only for the planned kills and the key rotation. |
| `stats_fresh` | At most 1% of samples are stale outside planned restarts. |
| `steady_load_succeeds` | Every load chunk through peer A succeeds, in every phase, except chunks that overlap a provider outage (the end of a session plus 15 s, or a freeze plus 15 s) or come within 90 s after a planned restart. |
| `recovers_from_disruption` | The tunnel is never down for more than 90 seconds outside planned restarts. |
| `sandbox_on` | Every helper ran with seccomp. |
| `bulk_completes` | Every bulk round finishes: the download and the upload each end within 300 seconds. A stalled session shows only here. |

The report shows the whole run, one cycle up close with its phases shaded, and a
table by hour. It is one HTML file with no network access.

The PostgreSQL container gets `CAP_SYS_PTRACE` so that the soak can count the
helper's descriptors from outside. The helper isn't dumpable, so without it only the
helper's own count would be available.
