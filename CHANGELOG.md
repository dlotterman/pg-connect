# Changelog

All notable changes to pg-connect are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/spec/v2.0.0.html). Pre-1.0 releases may
change behavior between minor versions.

pg-connect has one version number. The SQL package (`pg_connect.control`), the
compiled module (`pg_connect_version()`) and the helper
(`pg-connect-helper --version`) all report it, and
`test/ci/check_versions.py` checks that they agree. The launch word
(`pgc-supervised-v1`) and the status format (`PGCS0001`) between the extension
and the helper are versioned separately.

## [Unreleased]

### Fixed

- The helper returns packet buffers to the TCP/IP stack for reuse and closes
  both sides of a session if a TCP half-close fails.
- Helper shutdown now shares one cleanup deadline across outstanding
  handshakes, the tunnel and the optional OAuth server.
- Release builds now detect untracked files that Git does not ignore. Tarballs
  include only the SQL scripts installed by PGXS, even with `ALLOW_DIRTY=1`.
- Release builds require the OAuth module on PostgreSQL 18 and later.
  The install smoke test fails if a shared library is missing.

- `register` refuses a `--conf-out` that is, or links to, the key file, before
  it creates anything. It writes the conf file atomically, so a failed write
  keeps the old file and a symlink is replaced, not followed.
- `register` waits until the binding's status covers its current spec (and
  names the requested connector, gateway and network) before using it. A
  `Ready` left over from before a gateway move is no longer taken.
- `register --dns-name` compares existing record names without regard to case
  or a trailing dot, and fails when the record set list cannot be read, instead
  of publishing a second record for the same name.
- A session kept by a policy reload now counts against the rule its peer
  matches after the reload, so narrowing or merging rules no longer lets a peer
  exceed `max_connections_per_peer`.
- `make install` without Go on the `PATH` (as under `sudo`) installs the helper
  that an earlier `make` built, instead of skipping it.
- `test/supervisor/run_matrix.sh` exits non-zero when a PostgreSQL major fails,
  serially and in parallel, so CI no longer passes over failed tests.
  `helper/scripts/test.sh` stops at the first failing format or vet check.

### Added

- Optional TCP allocation and PostgreSQL benchmarks cover connection setup,
  query latency, bulk transfers and a slow reader alongside another peer.

### Changed

- Prepare 0.1.2 with clearer registration and connection accounting code.
  The SQL API, launch protocol and status packet are unchanged.
- Separate tunnel event handling from helper startup and shutdown. The C
  clock functions now say in their names how they handle a failed read.
- Document the separate startup checks in PostgreSQL and the helper, and
  update the contributor guides for the current test suites.

- The "cut off a peer" runbook covers broader rules that still match the peer,
  and how to confirm the cut-off. The quick start admits one exact loopback
  source, explains what the network-wide rule shares, and shows a query for
  current tunnel health.
- CI runs the local end-to-end test on PostgreSQL 18.

## [0.1.0] - 2026-12-16

First release. Tested on PostgreSQL 15 to 19 on Linux amd64 against a local
test provider, and on PostgreSQL 18 against Datum Connect in production.

### Added

- The `pg_connect` extension: a background worker that starts, supervises and
  stops the helper, and the SQL functions `pg_connect_ready()`,
  `pg_connect_stats()` and `pg_connect_version()`.
- `pg-connect-helper`: joins a Datum gVPC through Datum Connect (MASQUE
  CONNECT-IP) without a TUN device, admits peers by source prefix, and passes
  each connection to PostgreSQL from a per-peer loopback address that
  `pg_hba.conf` can match.
- `pg-connect-helper register`: one-time enrollment of the database as a
  Connect device (key, Connector, binding) through `datumctl`.
- `pg_connect_oauth` (PostgreSQL 18+): an OAuth validator module that lets
  PostgreSQL log users in with Datum access tokens, verified by the helper.
- `make` builds the helper as well as the extension when Go is installed.
- `pg-connect-helper register --dns-name NAME`: publishes the device address as
  `NAME.datum.internal` in the network's private DNS zone, so clients connect by
  name with `sslmode=verify-full`.
- Release tarballs for PostgreSQL 15 to 19 on Linux amd64, with the license
  texts of the bundled Go modules in `THIRD_PARTY_LICENSES`.
