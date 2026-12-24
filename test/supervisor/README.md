# pg_connect supervisor tests

The suite starts a fresh PostgreSQL cluster for each test. A fake helper
implements the [worker contract](../../docs/helper-contract.md) so tests can
control startup messages, packet contents and exit timing. For the real
helper, run the [local end-to-end suite](../README.md#end-to-end-local).

## Reproduce

From the repository root, choose a full matrix, a single major with the SQL
regression suite, or a subset of supervisor tests.

```sh
test/supervisor/run_matrix.sh -o /tmp/pgc-out
INSTALLCHECK=1 test/supervisor/run_matrix.sh -o /tmp/pgc-out 18
ONLY="malformed sighup" test/supervisor/run_matrix.sh -o /tmp/pgc-out 18
```

By default PostgreSQL 15 through 19 run in sequence. Set `MATRIX_PARALLEL=1`
to run them concurrently if disk space permits. Use a separate output
directory for each invocation. A failing major makes the runner exit nonzero.

Each major runs in a rootless container named `pgc-sup-pg<N>-<pid>` without
network access. On first use the runner builds `localhost/pgc-sup-pg<N>`
from the [Containerfile](Containerfile). PostgreSQL 18 and 19 use the
`:oauth` tag for the Kerberos headers needed by the validator.

Check `pg<N>/run.log`, `build.log`, `results.json` and `rc` under the output
directory. The runner builds the extension and the fake helper inside the
container. Its PID 1 process, `reaper.py`, reaps orphans.

## Files

- `fake_helper.c`: simulates the helper. The `--policy` file is its control file: `script=S;R;P:w2=1;loop`, `script.N=` per start, `argv_out`, `hup_out`.
- `run_tests.py`: runs the tests in parallel, each in its own cluster.
- `run_matrix.sh`, `run_installcheck.sh`, `Containerfile`, `reaper.py`: orchestration.
- `gen_vector.py`, `pgcs0002-vector.{hex,json}`: fallback PGCS0002 vector, generated independently of the C code.
- `wait_event_probe.c`: reads a worker's PGPROC wait event (from pg-iroh).

## Tests

| Test | What it proves |
| --- | --- |
| readiness | `S` alone is not ready; `R` is; one forked/entered/ready event; SQL generation equals the logged one |
| stats_decode | every column of `pg_connect_stats()` and `pg_connect_resources()` vs the words of a packet |
| golden_vectors | the Go helper's `test/contract/pgcs0002-vector.hex` and the fallback vector decode to the exact words (also cross-checks the `.json` against the hex) |
| malformed | status validation rules plus length/header/R-without-S/duplicate S, R/packet-before-S: reason logged, readiness and stats cleared, helper keeps running |
| malformed_sticky | after a rejection later valid packets do not resurrect state |
| valid_edges | boundary values (64 sessions, every legal state/transport pair, max u64 sequence) are accepted |
| dead_generations | queued R/stats from an already-dead child never publish (8 cycles) |
| stale | stats flip to `stale` after 3 s and keep their values |
| resources | `pg_connect_resources()`: NULL before a sample, words 28-33 up to 2^63 − 1, every sandbox flag in order, Landlock ABI, `stale` after 3 s, an empty list when nothing is on |
| sandbox_setting | `pg_connect.sandbox = on` sends nothing; `off` reaches the helper as `sandbox=off`; each change starts a new helper |
| launch_hygiene | exact argv in both GUC variants, empty GUCs omitted, fds are only 0-3, stdin `/dev/null`, fd 3 CLOEXEC, PDEATHSIG 9, only SIGHUP blocked, no ignored/caught signals |
| sighup / sigint_restart | SIGHUP and `pg_reload_conf()` forwarded without restart; SIGINT: old helper reaped, readiness cleared first, new increasing generation |
| exit_codes | codes 0-7, signal deaths; code 2 logged at WARNING; no `S` gives `helper_startup_unconfirmed` |
| replaced_parks | Exit 4 parks the worker until an operator resumes it |
| backoff_cap | delays 1,2,4,8,16,30,30 logged and measured (gaps 1.0, 2.0, 4.0, 8.0, 16.1, 30.1 s) |
| backoff_reset | 61 s alive resets to 1 s; then 2, 4; (1,2,1,2,4) |
| term_kill | helper ignoring TERM is KILLed 3.0 s after (drain 1 s + 2 s); cooperative helper exits 0; reaped |
| flood | 20000-packet flood: SIGHUP still forwarded, log bounded, shutdown completes |
| drop_extension | worker and helper survive DROP; recreate works |
| disabled | `enabled=off`: no worker, no helper, SQL inert, bad combinations not validated |
| config_errors | invalid configurations refuse server start with a precise message |
| guc_access | superuser-only, postmaster-only, reserved prefix, functions revoked |
| exec_checks | helper mode/owner/setuid/setgid/capability/missing and key/policy mode/owner/symlink/size/missing refused with no fork |
| parent_death | worker SIGKILL and postmaster SIGKILL kill the helper; crash recovery restores readiness |
| wait_event | PgConnectSupervisorMain on 17-19, generic Extension on 15/16; worker absent from `pg_stat_activity` |
| generation_log | log generation equals the SQL generation and increases |

## SQL regression tests

`INSTALLCHECK=1` runs the [package test](../pgxs/sql/package.sql) with and
without preloading. It checks the version, readiness, statistics columns,
privileges, extension removal and the upgrade from 0.1.0.

## Coverage limits

Timing checks allow for the worker's 200 ms poll interval. The backoff tests
take about 70 seconds each. This suite does not cover FreeBSD, musl, the
descriptor-by-descriptor close fallback, very high file descriptor limits,
immediate shutdown or `pg_upgrade`.
