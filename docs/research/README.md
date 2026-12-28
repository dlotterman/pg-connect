# Research notes

[Documentation](../README.md) · [Project overview](../../README.md)

These notes record findings from building pg-connect. The
[user guides](../README.md) describe how it behaves today.

- [Findings from Datum Connect](connect-findings.md): observations from
  production in December 2026. They cover enrollment, the tunnel, revocation,
  Compute workloads, private DNS, and login with a Datum token.
- [Local helper tests](helper-tests.md): the December 8, 2026 run with the test
  provider and the retired connect-go 0.2 build.
- [Design notes](design-notes.md): the reasons behind the design, the
  alternatives that were rejected, and the local measurements behind the default
  settings.
- [Lessons from other userspace stacks](userspace-stacks.md): what passt,
  gVisor's production users, LKL, Seastar, mTCP and two teaching stacks suggest
  for the helper's TCP/IP stack, with local measurements.
- [Why bulk transfers stalled](gvisor-stall.md): two behaviours of gVisor's TCP
  that let a short outage end a busy session, how they were found, and the two
  changes in the helper. From December 28, 2026.
- [Live run of 0.2.0](live-0.2.md): the SQL setup on a cloud VM with no public
  address, Compute clients in three regions, the TLS check, autostart, and key
  rotation against Datum Connect, from December 18, 2026.
- [Set up from SQL](sql-setup.md): a proposed design for setup and changes without
  files or restarts, with the tests behind its key storage.
- [Run from SQL without a superuser](sql-admin.md): the 0.3.0 design for a delegated
  administrator role and registration from SQL.
- [FreeBSD and Alpine Linux](platforms.md): a first check on another kernel, C
  library and compiler, with the local test provider, from December 18, 2026.
- [Lifecycle events](lifecycle.md): restarts, crashes, a frozen host, standbys,
  copies, a point-in-time restore, `pg_upgrade`, and an older helper, on a real
  server with the local test provider, from December 19, 2026.

- [Where the tunnel ends](edge-mode.md): why the tunnel ends inside the server,
  which deployments that doesn't fit, and a sketch of a gateway in front of many
  servers. A design note; nothing is built.
- [Application overlays compared](app-overlays.md): how much work Datum Connect,
  Tailscale, NetBird, Nebula, ZeroTier, iroh, OpenZiti and others put on an
  application, and why the helper needs a userspace TCP/IP stack. A desk study
  from December 21, 2026.
- [Datum Connect at the end of December 2026](connect-0.3.md): what changed in
  Connect, its SDKs and its gateway after December 10, and what pg-connect should
  adopt. A desk study from December 24, 2026.
- [Workload identity and pg-connect](workload-identity.md): why a workload's
  token can admit a client but not identify a peer to the server, and a proposed
  validator change that lets a client log in with a token from the same issuer.
  From December 28, 2026.

The live test scripts that produced these results are in
[`test/live/`](../../test/live/). They need a Datum project you own.
