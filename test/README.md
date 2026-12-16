# Tests

[Contributing](../CONTRIBUTING.md) · [Documentation](../docs/README.md)

The local integration suites use disposable rootless Podman containers
with fresh keys and databases. Never point a fixture at an existing database. Keep generated output
in the ignored `work/` directories or `test-results/`, and write findings up in
[docs/research](../docs/research/README.md).

## Quick checks

```sh
python3 test/ci/check_versions.py     # control file, module, helper and changelog agree
python3 test/ci/check_links.py        # relative links and anchors in the Markdown files resolve
test/ci/check_release_inputs.sh      # release builds reject untracked SQL files
```

`helper/scripts/test.sh` runs offline in `docker.io/library/golang:1.27-bookworm`.
On a fresh checkout, [prepare the helper dependencies](../helper/README.md#build-and-test)
first. Then run the format, vet and race checks from the repository root.

```sh
helper/scripts/test.sh
```

## PostgreSQL regression test

PostgreSQL compares `pgxs/sql/package.sql` with `pgxs/expected/package.out`.
After `make install` into a server you can throw away:

```sh
make installcheck
```

## Supervisor tests (PostgreSQL 15-19)

`supervisor/` tests the background worker against a fake helper that follows
[the helper contract](../docs/helper-contract.md): startup checks, restarts and
backoff, parking, shutdown, the status channel and the SQL functions.

```sh
test/supervisor/run_matrix.sh -o /tmp/pgc-out          # 15 16 17 18 19, about 6 minutes each
INSTALLCHECK=1 test/supervisor/run_matrix.sh 18        # plus the PGXS regression test
```

It builds the images `localhost/pgc-sup-pg<N>` on first use. See
[supervisor/README.md](supervisor/README.md).

## End to end, local

These run the real extension supervising the real helper in PostgreSQL 18,
against a local test provider (connect-go's `masquetest`, patched). No Datum
account is needed. Build first with `helper/fetch-deps.sh && helper/scripts/build.sh`.

| Script | What it checks |
| --- | --- |
| `e2e/run.sh` | Startup and readiness, psql with `verify-full` and SCRAM through the tunnel, policy reload, helper restarts, reconnects, shutdown |
| `e2e/addr-assign.sh` | The provider changes the address mid-session |
| `e2e/addr-replace.sh` | Two servers with the same key: the first is parked, not flapping |
| `e2e/oauth.sh` | OAuth login through the tunnel against a fake issuer |
| `oauth/run.sh` | The OAuth validator module on PostgreSQL 18 and 19 |
| `helper/scripts/integration.sh` | The helper alone under a status-channel stand-in: launch rules, admission and limits, reload, drain, revocation, exit codes |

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
| `live/run.sh` | A server and a client join, psql with `verify-full`, admission, h3 and h2, 8 MiB each way |
| `live/torture.sh` | Restart, takeover, revocation and transport cases (`CASES=abcdefghk`) |
| `live/demo.sh` | A Datum Compute workload writes into the database over the gVPC |

Results from past runs are in [docs/research](../docs/research/README.md).
