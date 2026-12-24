# Lifecycle tests

[Tests](../README.md)

These tests put a real server through the events that a platform runs it through:
restarts, crashes, a frozen host, standbys, copies, restores, upgrades, setting
changes, and a helper from another release. Each case prints `PASS` and `FAIL`
lines, and `MEASURE` lines with times. The results are written up in
[Lifecycle events](../../docs/research/lifecycle.md).

The tests run the real extension and helper against the local test provider
(`helper/test/harness`), not Datum Connect, with the setup from SQL.

## Run it

Build the helper, the harness and the supervisor images first, as for the
end-to-end tests:

```sh
helper/fetch-deps.sh && helper/scripts/build.sh
test/supervisor/run_matrix.sh 17 18     # builds localhost/pgc-sup-pg17 and pg18 on first use
```

Then run every case on PostgreSQL 18, in about 9 minutes:

```sh
test/lifecycle/run.sh
```

To run some cases, list them in `CASES`. The setup always runs first:

```sh
CASES="2 4 9" test/lifecycle/run.sh
```

Other settings:

| Variable | Default | What it sets |
| --- | --- | --- |
| `PG_MAJOR` | `18` | The PostgreSQL major version of every server |
| `OLD_MAJOR` | `PG_MAJOR` − 1 | The version that case 8 upgrades from |
| `FREEZES` | `10 30` | The lengths of the freezes in case 4, in seconds |
| `REL` | the 0.2.0 tarball in `release-output/0.2.0/` | The older release for case 11 |
| `KEEP` | `0` | `1` leaves the containers and volumes after the run |

The servers run the official `postgres` image, with the extension built in the
supervisor image and bind-mounted. The run builds no image. Containers are
named `pgc-life-*`; output goes to `test/lifecycle/work/`, which is ignored.

## What each case checks

All servers share the test provider's network namespace. The primary listens on
port 5432, and a second server (a standby, a copy, or a restore) on port 5433. A
client container opens sessions through the tunnel, as peer `127.0.1.17` with
`sslmode=verify-full`, and directly over loopback. The provider gives the
session to the newest client with the key, as Datum Connect does, so the port that
answers through the tunnel shows which server holds it.

| Case | Event | What it checks |
| --- | --- | --- |
| 1 | `podman restart` | The tunnel comes back by itself. Time from the postmaster start to readiness. |
| 2 | `kill -9` of the helper | A new generation, the same postmaster, a direct session survives, OOM scores |
| 3 | `kill -9` of a backend, then of the postmaster | The helper goes with the crash restart, and comes back after recovery |
| 4 | `SIGSTOP` of the supervisor alone, then of every process in the container | Status after the stall; a tunnelled session open across the freeze; time until the tunnel serves again |
| 5 | A streaming standby, then a promotion | The standby runs no helper. The promoted standby is `held` until `pg_connect_start()`. The old primary started again without fencing. |
| 6 | A copy started without recovery | With another `pg_connect.instance`, the copy is `held`. With none, it takes the tunnel. |
| 7 | A point-in-time restore | The restore is on a new timeline and `held` |
| 8 | `pg_upgrade` from `OLD_MAJOR` | The key and the peers survive. Whether pg_upgrade's own server starts run the helper. |
| 9 | `pg_connect.max_connections` changed live | The memory limit follows, with the same helper |
| 10 | `pg_connect_stop()`, `pg_connect_start()`, server stop and start | Times to stop and to ready; a stopped tunnel stays stopped |
| 11 | The 0.2.0 helper under this worker | What the worker logs and what `pg_connect_status()` says |
