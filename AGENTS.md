# AGENTS.md

Guidance for coding agents working in this repository. Read this first; it is
short on purpose and links to the detail.

## What this is

pg-connect is an experimental PostgreSQL extension that puts a PostgreSQL
server on a [Datum](https://www.datum.net/) gVPC through Datum Connect, with no
sidecar process to run and no TUN device or root. It has two parts:

- **C extension** (`src/pg_connect.c`): a background worker that starts,
  supervises and stops the helper, plus SQL functions (`pg_connect_ready()`,
  `pg_connect_stats()`, `pg_connect_version()`). `src/pg_connect_oauth.c` is an
  optional OAuth validator module for PostgreSQL 18+.
- **Go helper** (`helper/`): the `pg-connect-helper` binary. It joins the gVPC
  with connect-go (MASQUE CONNECT-IP), runs a userspace TCP/IP stack (gVisor)
  on the device's address, admits peers by source prefix, and opens a loopback
  connection to PostgreSQL from a per-peer address that `pg_hba.conf` matches.
  It also has `keygen`, `register` and `unregister` (one-time enrollment with
  the Datum API, `helper/internal/datumapi`) and
  `oauth-serve` modes.

PostgreSQL still does TLS, login and permissions. Admission by source prefix is
a separate, earlier check.

## Repository map

| Path | What lives there |
| --- | --- |
| `src/`, `sql/`, `pg_connect.control`, `Makefile` | The extension (PGXS). `make` also builds the helper when Go is installed. |
| `Containerfile`, `.dockerignore` | The official PostgreSQL image with pg-connect installed. The ignore file is an allowlist: add new build inputs to it. |
| `helper/` | The Go helper. `go.mod` uses public modules; `go.harness.mod` adds a patched connect-go for test builds only. |
| `test/` | Regression, supervisor, end-to-end and live tests. See `test/README.md`. |
| `scripts/release/` | Release tarballs (`build.sh`), their install smoke test (`smoke.sh`), and release notes (`notes.sh`). `.github/workflows/release.yml` runs them. |
| `docs/` | User and contributor documentation. `docs/README.md` is the index. |
| `docs/helper-contract.md` | The interface between the extension and the helper. |
| `docs/research/` | Findings from live runs against Datum Connect, and design notes. |

Ignored local output: `helper/bin/`, `helper/.cache/`, `helper/third_party/`,
`helper/work/`, `test/*/work/`, `test/live/secrets/`, `test-results/`,
`release-output/`.

## Build and check

```sh
make PG_CONFIG=/usr/lib/postgresql/18/bin/pg_config with_llvm=no
python3 test/ci/check_versions.py
helper/fetch-deps.sh && helper/scripts/test.sh
```

`helper/scripts/*.sh` run Go in a pinned container (`golang:1.27-bookworm`),
offline once the module cache is filled. The heavier suites are listed in
[test/README.md](test/README.md).

## Rules for code changes

- `CREATE EXTENSION` only installs SQL functions in one database. The worker
  and helper belong to the cluster and start from `postgresql.conf`. Never
  blur the two, and never infer tunnel readiness from `CREATE EXTENSION`.
- The launch word `pgc-supervised-v1`, the exit codes and the `PGCS0001` status
  packet are a contract between the C worker and the helper
  ([docs/helper-contract.md](docs/helper-contract.md)). Change both sides and
  the contract together.
- Keep test-only code out of the production binary: `scripts/build.sh` fails if
  `masquetest`, test hooks or the dck1 verifier are linked in.
- Open an issue before adding a runtime setting (`pg_connect.*` or a helper flag).
- Bump the version in all places `test/ci/check_versions.py` checks, and add a
  CHANGELOG entry.
- Keep support claims within what was tested: PostgreSQL major, platform, and
  whether it ran against the local test provider or real Datum Connect.

## Rules for secrets and live tests

- Never print, log or commit private keys, `dck1` tokens, Datum access tokens or
  passwords. Keys live in 0600 files outside the repo or in the ignored
  `test/live/secrets/`.
- Live tests create objects in a real Datum project; run them only with
  `PROJECT` set to a project you own, and clean up what they create.

## Rules for documentation

- Follow [CONTRIBUTING.md](CONTRIBUTING.md#write-documentation) and the Google
  developer documentation style guide: task first, short sentences, commands next
  to the task.
- `docs/container.md` and `test/container/run.sh` describe the same steps. Change
  them together.
- Lasting findings from live runs go in `docs/research/`, not in user guides.
  Record facts, not names: no project, organization, gateway or person.
