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
- [Live run of 0.2.0](live-0.2.md): the SQL setup on a cloud VM with no public
  address, Compute clients in three regions, the TLS check, autostart, and key
  rotation against Datum Connect, from December 18, 2026.
- [Set up from SQL](sql-setup.md): a proposed design for setup and changes without
  files or restarts, with the tests behind its key storage.
- [Run from SQL without a superuser](sql-admin.md): the 0.3.0 design for a delegated
  administrator role and registration from SQL.
- [FreeBSD and Alpine Linux](platforms.md): a first check on another kernel, C
  library and compiler, with the local test provider, from December 18, 2026.

The live test scripts that produced these results are in
[`test/live/`](../../test/live/). They need a Datum project you own.
