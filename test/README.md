# Tests

[Contributing](../CONTRIBUTING.md) · [Documentation](../docs/README.md)

The local integration suites use disposable rootless Podman containers with fresh
keys and databases. Never point a fixture at an existing database. Keep generated
output in the ignored `work/` directories or `test-results/`, and write findings up in
[docs/research](../docs/research/README.md).

## Quick checks

```sh
python3 test/ci/check_versions.py     # control file, module, helper, and changelog agree
python3 test/ci/check_links.py        # relative links and anchors in the Markdown files resolve
test/ci/check_release_inputs.sh      # release builds reject untracked SQL files
```

`helper/scripts/test.sh` runs offline in `docker.io/library/golang:1.27-bookworm`.
On a fresh checkout, [prepare the helper dependencies](../helper/README.md#build-and-test)
first. Then run the format, vet, and race checks from the repository root.

```sh
helper/scripts/test.sh
```

On FreeBSD, the `splice` tests connect from `127.0.1.17`, `127.0.1.18`,
`127.0.1.50` and `127.0.1.99`, and skip unless those addresses are on `lo0`. For
the steps used to check FreeBSD and Alpine Linux, see
[FreeBSD and Alpine Linux](../docs/research/platforms.md#how-to-repeat-it).

## What CI runs

On each pull request and each push to `main`, GitHub Actions runs the quick checks,
the helper tests, and the supervisor, container, and end-to-end tests on PostgreSQL 19
only. Before you merge a change to the extension, the `Containerfile`, or the
supported versions, test the other major versions too. Either run the scripts on this
page locally, or start the full matrix on GitHub:

```sh
gh workflow run ci.yml --ref BRANCH -f all_majors=true
```

Release tags always build and install-test the tarballs for PostgreSQL 15 to 19.

## PostgreSQL regression test

PostgreSQL compares `pgxs/sql/package.sql` with `pgxs/expected/package.out`.
After `make install` into a server you can throw away:

```sh
make installcheck
```

## Supervisor tests (PostgreSQL 15-19)

`supervisor/` tests the background worker against a fake helper that follows
[the helper contract](../docs/helper-contract.md): startup checks, restarts and
backoff, parking, shutdown, live and refused setting changes, the status channel, and
the SQL functions.

```sh
test/supervisor/run_matrix.sh -o /tmp/pgc-out          # 15 16 17 18 19, about 6 minutes each
INSTALLCHECK=1 test/supervisor/run_matrix.sh 18        # plus the PGXS regression test
```

It builds the images `localhost/pgc-sup-pg<N>` on first use. See
[supervisor/README.md](supervisor/README.md).

## End to end, local

These run the real extension supervising the real helper in PostgreSQL 18
(for `e2e/run.sh`, set `PG_MAJOR` to choose another major version), against a local test provider (connect-go's `masquetest`, patched). No Datum
account is needed. Build first with `helper/fetch-deps.sh && helper/scripts/build.sh`.

| Script | What it checks |
| --- | --- |
| `e2e/run.sh` | Startup and readiness, psql with `verify-full` and SCRAM through the tunnel, policy and setting changes without a restart, helper restarts, reconnects, shutdown |
| `e2e/addr-assign.sh` | The provider changes the address mid-session |
| `e2e/addr-replace.sh` | Two servers with the same key: the first is parked, not flapping |
| `lifecycle/run.sh` | Lifecycle events: restarts, crashes, a frozen host, a standby and its promotion, copies, a point-in-time restore, `pg_upgrade`, live limits, and an older helper. See [lifecycle/README.md](lifecycle/README.md). |
| `e2e/oauth.sh` | OAuth login through the tunnel against a fake issuer |
| `oauth/run.sh` | The OAuth validator module on PostgreSQL 18 and 19 |
| `helper/scripts/integration.sh` | The helper alone under a status-channel stand-in: launch rules, admission and limits, reload, drain, revocation, the reconnects a gateway asks for, single-use key tokens, exit codes |

## Measure local network performance

After building the helper and harness, run these from the repository root.

```sh
OFFLINE=1 helper/scripts/gocmd.sh go test -modfile=go.harness.mod -tags harness \
  -run '^$' -bench '^BenchmarkTCPStream$' -benchmem -benchtime=3x -count=3 ./internal/netstack
BENCHMARK=1 test/e2e/run.sh
```

The Go benchmark transfers 8 MiB between two in-memory TCP stacks and
verifies the checksum. Allocation totals include both endpoints and the
packet pump. The test runs without PostgreSQL or a tunnel.

The second command runs the normal end-to-end suite with extra measurements
in the disposable cluster. It enables a direct TLS connection on loopback
for comparison. Both paths use certificate verification and SCRAM channel
binding. Results appear in `test/e2e/work/e2e.out`.

- Compare 100 warm `SELECT 1` queries and 20 new connections per path.
  New connection time includes starting psql, TLS, login, and one query.
- Compare 8 MiB `COPY FROM` and `COPY TO` transfers. The latter includes
  ordering and formatting the rows. Check the round trip with SHA-256.
- Stop reading a large result on one peer, confirm PostgreSQL is waiting
  on `ClientWrite`, and measure queries from another peer. Session recovery
  includes the delay until the next stats sample. Peak RSS covers the
  helper's lifetime up to that point, including startup.

Timing varies with the host. Compare repeated runs under the same load.
Only correctness checks and timeouts can fail the suite.

## Soak: a day of scheduled load

`soak/run.sh` runs light pgbench load through the tunnel against the local test
provider for 24 hours. The load follows an hourly pattern: steady, churn, idle,
bulk copy, pressure, live reconfiguration, and a provider disruption. It samples the
helper's memory, descriptors, threads and sessions every 5 seconds and writes a
report with charts. The report fails if memory grows at rest, a session outlives
idle, or the helper restarts when no restart was planned.

```sh
test/soak/run.sh                                   # 24 hours
SOAK_HOURS=0.5 SOAK_CYCLE_MINUTES=10 test/soak/run.sh   # a 30-minute rehearsal
```

See [soak/README.md](soak/README.md).

## Container image

```sh
test/container/run.sh                  # PostgreSQL 18
test/container/run.sh 15 16 17 18 19   # every supported major version
```

The test builds the [Containerfile](../Containerfile) and follows
[Run in a container](../docs/container.md), up to the start of the helper. It
leaves the images `localhost/pgc-container-pg<N>`. To test the tunnel in one of
these images, build the helper and harness, and then run the end-to-end suite
against it:

```sh
PG_MAJOR=19 IMG=localhost/pgc-container-pg19 test/e2e/run.sh
```

## Release tarballs

```sh
scripts/release/build.sh && scripts/release/smoke.sh
```

Builds one tarball per PostgreSQL major and installs each into a clean
`postgres:N` image. See [releases](../docs/releases.md).

## Live, against Datum Connect

`live/` runs against a real Datum project: it creates Connectors, bindings and
(once) a `ConnectGateway`, and starts PostgreSQL and client containers. It
needs `datumctl` logged in, a project you own (`PROJECT=...`), and Datum's
`connectd` client binary at `test/live/work/connectd`. Keys go in the ignored
`test/live/secrets/` with mode 0600.

| Script | What it does |
| --- | --- |
| `live/run.sh` | A server and a client join, psql with `verify-full`, admission, h3 and h2, 8 MiB each way, and whether the gateway accepts a key token twice |
| `live/torture.sh` | Restart, takeover, revocation, and transport cases (`CASES=abcdefghk`) |
| `live/demo.sh` | A Datum Compute workload writes into the database over the gVPC |

Results from past runs are in [docs/research](../docs/research/README.md).
