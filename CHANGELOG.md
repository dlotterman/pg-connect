# Changelog

All notable changes to pg-connect are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/spec/v2.0.0.html). Pre-1.0 releases may
change behavior between minor versions.

pg-connect has one version number. The SQL package (`pg_connect.control`), the
compiled module (`pg_connect_version()`) and the helper
(`pg-connect-helper --version`) all report it, and
`test/ci/check_versions.py` checks that they agree. The launch word
(`pgc-supervised-v2`) and the message formats (`PGCC0001`, `PGCS0002`) between the
extension and the helper are versioned separately.

## [Unreleased]

## [0.3.0] - 2026-12-28

### Added

- `pg-connect-helper status` shows what Connect reports for a device: whether its
  binding is Ready, its address, and whether the gateway holds a session for it,
  over which transport and since when. Connect doesn't always report the session
  yet, so `pg_connect_ready()` remains the test of readiness.
- `register` and `pg_connect_configure_from()` take the device's address from the
  binding's `status.assignedAddress`, with or without `/128`, and refuse one
  outside the binding's `/96`. Where it holds the `/96` itself, as the service
  wrote it on 2026-12-24, or is absent, they use the first address of the `/96`,
  as before.
- `pg_connect_registration()` returns the `Connector` and `ConnectNetworkBinding`
  for the device key, for `datumctl apply`. `pg_connect_configure_from()` sets up
  the gateway from a Ready binding. Together they register a database without
  `pg-connect-helper register`.
- Guides for letting a role that isn't a superuser run the tunnel with
  `GRANT EXECUTE`.
- `pg_connect_resources()` reports the helper's memory, open files, goroutines,
  threads and confinement. They come in a new status packet, `PGCS0002`, so install
  the extension and the helper of one version together.
- The helper confines itself once it has read its files: no new privileges,
  Landlock rules for files, TCP ports and abstract sockets, and a seccomp allowlist
  of 67 system calls on x86_64 (arm64 too), with argument checks on `clone`,
  `socket`, `mmap`, `mprotect`, `kill`, `tgkill` and `prlimit64`. Where the kernel
  lacks a layer, the helper runs without it and `pg_connect_resources()` says so.
  Moving `pg_connect.policy_file` to another directory starts a new helper, which
  may read the new one.
  [The helper's limits](docs/security.md) describes each layer for an operator's
  review. Tested on Linux 6.12 x86_64 with the local test provider.
- `pg_connect.sandbox` (default `on`) turns the helper's confinement off and on. A
  change starts a new helper.
- The helper sets fixed resource ceilings whatever the sandbox setting: a memory
  limit of 64 MiB plus 2.5 MiB per allowed session, which follows
  `pg_connect.max_connections` without a restart; at most 2176 descriptors and 512
  threads; no core files; not dumpable; and an OOM score of 1000, so that the kernel
  kills the helper before a PostgreSQL process under memory pressure.
- A soak test (`test/soak/`): a day of light load that changes by phase, with the
  helper sampled every 5 seconds, checks for growth, and an HTML report. A day on
  the final code passed 9 of its 10 checks. 1 of 482 bulk copies stalled, in the
  userspace TCP stack; [the helper's limits](docs/security.md#what-it-costs) has
  the results. `TestBulkStress` (harness tag) reproduces the stall without a tunnel.
- The helper integration test drives the reconnects a Connect gateway asks for:
  a 401 while a new key spreads, a 503 with `Retry-After`, and a session ended
  for a newer session (reason 3), a retired credential (reason 2) or another
  client (reason 1, exit code 4). Tested with the local test provider.
- The helper integration test can spend each key token, as a gateway may: a
  repeat gets 503 `token_in_use`. The helper comes up on HTTP/2 when
  HTTP/3 spent the first token, moves back to HTTP/3 with a new one, and
  reconnects without a repeat. Set `OLD_HBIN` to a helper built on the older
  connect-go to see it stay on HTTP/2. Tested with the local test provider.
- Stage T of the live test asks the gateway whether it accepts a Connector key
  token twice (`pgc-harness tokenreuse`, test-only).
- Two outage tests for the helper's TCP/IP stack (`TestOutageRecovery` and
  `TestUserTimeoutAfterRecovery`, harness tag), and a stall probe for
  `TestBulkStress` (`PGC_STRESS_PROBE=1`) that reports both ends' TCP state and
  timers when a copy stops.
- A research note on why bulk transfers stalled in the helper's TCP/IP stack
  (`docs/research/gvisor-stall.md`).
- A design note on ending the tunnel in front of the servers instead of inside them
  (`docs/research/edge-mode.md`).
- A research note comparing Datum Connect with other overlay libraries for
  applications (`docs/research/app-overlays.md`).
- A lifecycle test (`test/lifecycle/`) runs a server through restarts, crashes, a
  frozen host, a standby and its promotion, copies, a point-in-time restore,
  `pg_upgrade`, and a helper from 0.2.0. Results are in
  `docs/research/lifecycle.md`.
- FreeBSD build instructions, and the loopback aliases FreeBSD needs for the
  helper's source addresses. When a source address isn't local, the helper's
  `backend dial failed` log line says how to add it.
- A research note on what Datum's workload identity can and can't do for
  pg-connect (`docs/research/workload-identity.md`).

### Changed

- The helper uses connect-go from December 23, 2026, and needs Go 1.27.5 or later
  to build. When the tunnel falls back to HTTP/2, each later try on HTTP/3 signs a
  new token. Before, it reused the first token, which expires after 120 seconds,
  so a move back after that could be refused. Gateways that accept each token
  once refuse the reused token at once, and a helper on the older connect-go then
  stays on HTTP/2. When a move back fails, HTTP/2 stays up, and the gateway's
  reason for a refusal appears in the log.
- With a key file, the helper signs its tokens with connect-go's Connector key
  instead of its own signer. A key the gateway refuses with 403 ends the helper
  at once with exit code 3 (`credential_revoked`); a 401 is retried for 30 seconds
  first, which covers a new key that Datum hasn't yet spread to every gateway.
  Tokens last 300 seconds. connect-go refuses an IP address as the authority with
  a key, so name the gateway by host name, and use `pg_connect.endpoint` to reach
  it at another address. The test providers now name `localhost` and set
  `pg_connect.endpoint`.
- `register` and `pg_connect_configure_from()` refuse a binding whose gateway is
  an IP address, because a Connector key needs a host name. An empty
  `status.assignedAddress` counts as absent in both.
- `register` refuses a gateway that Connect reports can never be ready because its
  hostname was retired (Ready `False`, reason `HostnameRetired`), and says to
  create the gateway again. When it picks the gateway itself, it passes over
  retired ones. `status` reports a retired gateway.
- Only a superuser can pass `source` to `pg_connect_allow()` or turn the TLS check
  off with `pg_connect_configure()`. Other roles with `EXECUTE` get a new address
  from the automatic range, and can turn the TLS check on.
- `pg_connect_configure()` and `pg_connect.authority` refuse an authority that the
  helper refuses, such as one with a path, a user, or a port outside 1 to 65535.
  Before, such a value replaced a running helper with one that couldn't start.
- `register` applies the helper's checks to the authority and gVPC in a binding.
- The upgrade guide uses `ALTER EXTENSION pg_connect UPDATE` without a version, and
  `test/ci/check_versions.py` fails on a guide that names another version.
- The worker sends each settings message with `MSG_EOR`, and refuses one longer
  than the socket carries whole (64 KiB by default on FreeBSD) instead of sending
  part of it. A reload that is too long leaves the running helper as it was, even
  one that would otherwise need a new helper, and the same settings are sent on
  the next reload.

### Fixed

- A short outage, such as a tunnel reconnect, could end a busy session. After a
  retransmission timeout, gVisor's RACK loss detection left the helper's TCP
  resending about two segments per timeout, and a 300 ms outage outlasted the
  session's 20 s user timeout. The helper now turns RACK off, and a busy session
  recovers in about 0.3 s. Under random loss, bulk copies are about 12 to 17%
  slower with the helper's buffers in the local stress test, and no longer stall.
- The user timeout could end a busy session whose peer was still answering,
  without an RST. gVisor measures it from the first retransmission since all sent
  data was last acknowledged, which a long transfer may never reach. The helper
  now applies it itself: a connection that has had to resend data, and hears
  nothing from the peer for 4 × `keepalive_ms`, is reset.
- A worker that couldn't run for more than 3 seconds, such as on a frozen or
  overloaded host, lost the helper's status until the next new helper:
  `pg_connect_ready()` stayed false while the tunnel worked. The worker now drops
  status samples that went stale while it waited, and reads the next one.
- `pg_upgrade` started the helper in both of its server runs, and each helper
  joined the network with the device key. Run on a copy, it took the tunnel from the
  server in service. The worker no longer starts in binary upgrade mode.
- When the worker rejects the helper's status, such as from a helper of another
  version, `pg_connect_status()` says why instead of showing `starting` with no
  detail.
- When the gateway refuses the device key while a key from `pg_connect_rotate_key()`
  waits to be applied, `pg_connect_status()` says to run
  `pg_connect_rotate_key(true)`.
- The configuration guide says that changing `pg_connect.instance` or
  `pg_connect.autostart` on a running server can hold its tunnel at once.
- Each session's TCP buffers in the helper are fixed at 1 MiB each way. gVisor let a
  send buffer grow to 4 MiB, so memory per session had no fixed bound.
- `BENCHMARK=1 test/e2e/run.sh` found the helper only where the container image
  installs it.
- `test/e2e/addr-assign.sh` exited 0 when a check failed.
- `test/e2e/oauth.sh` expected OAuth settings on the helper's command line, where
  they haven't been since the settings moved to descriptor 4.
- The extension and the helper build on FreeBSD.
- On FreeBSD, settings messages that queued up before the helper read them
  arrived as one, and the helper refused that reload.

## [0.2.0] - 2026-12-18

### Added

- Set up the tunnel with SQL instead of files: `pg_connect_public_key()`,
  `pg_connect_configure()`, `pg_connect_allow()`, `pg_connect_deny()`,
  `pg_connect_peers()`, `pg_connect_start()`, `pg_connect_stop()`, and
  `pg_connect_rotate_key()`. Changes take effect at commit; peer changes keep open
  sessions. An extension table holds the device key. Only a superuser can read it,
  and logical replication and `pg_dump` leave it out. The worker uses the SQL setup
  when `postgresql.conf` has no tunnel setting. Tested on
  PostgreSQL 15-19 with the local test provider, and on PostgreSQL 18 against Datum
  Connect.
- `pg_connect_status()` says whether the setup comes from files or SQL, what the
  worker is doing, and why.
- `pg_connect.autostart` (`same_server`, `always`, `off`) and `pg_connect.instance`
  keep a restored copy or a promoted standby from starting the tunnel by itself and
  taking it from the server it came from. The status is then `held`, and
  `pg_connect_start()` moves the tunnel to that server.
- `pg_connect.database` names the database that holds the SQL setup (`postgres`).
  The worker doesn't stay connected to it: a short-lived worker reads the setup after
  each change, so `DROP DATABASE` and `CREATE DATABASE ... TEMPLATE` work on it, and
  a missing database is the status `no_database` rather than a worker that restarts.
- A SQL setup refuses a peer whose session doesn't start with TLS, because the
  tunnel ends at the Connect gateway. `pg_connect_configure(require_tls => false)`
  turns the check off. Its arguments are now optional, and `NULL` keeps a value.
- `pg-connect-helper register --public-key` without `--key-file` prints the
  `pg_connect_configure()` statement to run.
- `pg-connect-helper keygen --key-file -` prints a new key instead of storing it.
- `pg-connect-helper keygen` and `register --public-key` enroll a database from
  another machine, so the database server never holds a Datum credential.
- `pg-connect-helper unregister` deletes the Connector, binding, and DNS record
  that `register` created.

### Changed

- The extension version is 0.2.0. Run `ALTER EXTENSION pg_connect UPDATE` in each
  database that has it. The extension is no longer relocatable.
- `pg_connect.enabled` is on by default. With nothing set up, the worker waits.
- An empty `pg_connect.helper_path` (the default) means `pg-connect-helper` next to
  `postgres`, and an empty `pg_connect.backend_address` (the default) means
  `127.0.0.1` and the server's `port`.
- When a helper is replaced right away, it drains for at most 1 second (SIGINT)
  instead of `drain_timeout_ms`.
- The helper sends statistics as soon as the tunnel state or address changes, and
  before it reports readiness, so `pg_connect_stats()` agrees with
  `pg_connect_ready()`.
- `SELECT pg_reload_conf()` now applies every `pg_connect.*` setting except `enabled`
  and `helper_path`. The policy, limits, and timers change under open sessions. Other
  settings restart only the helper, which disconnects tunnelled sessions. Settings
  that fail the worker's checks leave the running helper alone. The checks don't cover
  the contents of key, grant, and CA files.
- The worker sends settings to the helper over a private socket instead of the
  command line (`pgc-supervised-v2`). Install the extension and the helper together,
  as before, and restart PostgreSQL.
- **Breaking:** `register` calls the Datum API itself and no longer needs
  `datumctl`. Pass `--credentials-file` (a service account) or `--token-file`. The
  `--datumctl` option is removed. The helper gains no new Go modules.
- The README, the guides, and the container guide set up the tunnel with SQL. The
  only line pg-connect needs in `postgresql.conf` is `shared_preload_libraries`,
  and the container needs no key or policy file. The guides describe the setup in
  `postgresql.conf` as the alternative, and [Installation](docs/install.md) shows
  how to move from it.
- The README and guides explain that pg-connect is built on connect-go and how it
  relates to Datum Connect, Connectors, gVPC, and Galactic. They link to Datum's
  documentation, source code, and blog posts.
- CI tests PostgreSQL 19 on each pull request. The other major versions run locally or
  on request, and release tags still cover 15 to 19.
- The release build fails if a module needs a newer glibc than the 2.33 that
  [Releases](docs/releases.md) states, so the tarballs keep loading on Debian 12.

### Fixed

- A stalled tunnel no longer blocks the helper's TCP/IP stack. Before, while
  connect-go reconnected, keepalives and user timeouts stopped ending
  sessions and closing a session could hang. The helper now drops packets the
  tunnel can't take, and TCP sends them again. Its outbound queue is 256
  packets instead of 1024.
- A peer that sends a SYN and never completes the handshake is reset after
  `setup_timeout_ms`, and its backend connection is closed. Before, it held a
  session slot and a PostgreSQL connection for about two minutes.

## [0.1.2] - 2026-12-17

First release published on GitHub.

### Added

- A `Containerfile` that builds pg-connect into the official PostgreSQL image,
  for PostgreSQL 15 to 19, and a [guide](docs/container.md) to running it. CI
  builds the image and runs the end-to-end test against it.
- A release workflow that builds and tests the tarballs when a version tag is
  pushed, signs a build provenance attestation, and drafts the GitHub release.
- Optional TCP allocation and PostgreSQL benchmarks cover connection setup, query
  latency, bulk transfers, and a slow reader alongside another peer.

### Changed

- The version is now 0.1.2. The SQL API, launch protocol, and status packet are
  unchanged.
- The README and guides follow the Google developer documentation style guide. The
  README states what was tested in one table.
- The quick start admits one exact loopback source, explains what the
  network-wide rule shares, and shows a query for current tunnel health.
- The "Cut off a peer" runbook covers broader rules that still match the peer, and
  how to confirm the cut-off.
- The configuration reference describes the separate startup checks in PostgreSQL
  and the helper.
- Tunnel event handling is separate from helper startup and shutdown, and the
  registration and connection accounting code is clearer. The C clock functions
  state in their names how they handle a failed read.
- The release tarballs state the oldest glibc that they work with, 2.33, instead of
  the version on the build system. The install test also runs on Debian 12.
- CI runs the local end-to-end test on PostgreSQL 18.

### Fixed

- The helper returns packet buffers to the TCP/IP stack for reuse, and closes both
  sides of a session if a TCP half-close fails.
- Helper shutdown shares one cleanup deadline across outstanding handshakes, the
  tunnel, and the optional OAuth server.
- A session kept by a policy reload counts against the rule that its peer matches
  after the reload, so narrowing or merging rules no longer lets a peer exceed
  `max_connections_per_peer`.
- `register` refuses a `--conf-out` that is, or links to, the key file, before it
  creates anything. It writes the conf file atomically, so a failed write keeps the
  old file, and a symlink is replaced, not followed.
- `register` waits until the binding's status covers its current spec (and names
  the requested connector, gateway, and network) before using it. It no longer
  accepts a `Ready` condition left over from before a gateway move.
- `register --dns-name` compares existing record names without regard to case or a
  trailing dot. It fails when it can't read the record set list, instead of
  publishing a second record for the same name.
- `make install` without Go on the `PATH` (as under `sudo`) installs the helper
  that an earlier `make` built, instead of skipping it.
- Release builds detect untracked files that Git doesn't ignore. Tarballs include
  only the SQL scripts installed by PGXS, even with `ALLOW_DIRTY=1`.
- Release builds require the OAuth module on PostgreSQL 18 and later. The install
  smoke test fails if a shared library is missing.
- The end-to-end test stops the server before it checks for a clean shutdown. On
  PostgreSQL 18 it used the wrong data directory and passed without stopping it.
- `test/supervisor/run_matrix.sh` exits non-zero when a PostgreSQL major version
  fails, serially and in parallel, so CI no longer passes over failed tests.
  `helper/scripts/test.sh` stops at the first failing format or vet check.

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
