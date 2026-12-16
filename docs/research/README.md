# Research notes

[Documentation](../README.md) · [Project overview](../../README.md)

These notes record what we learned building pg-connect. The
[user guides](../README.md) describe how it behaves today.

- [What we learned running against Datum Connect](connect-findings.md):
  observations from production in December 2026. Covers enrollment, the
  tunnel, revocation, Compute workloads, private DNS and login with a Datum
  token.
- [Local helper tests](helper-tests.md) record the December 8 run with the
  test provider and the retired connect-go 0.2 build.
- [Design notes](design-notes.md): why the design looks the way it does, the
  alternatives we dropped, and the local measurements behind the supervisor's
  and helper's defaults.

The live test scripts that produced these results are in
[`test/live/`](../../test/live/). They need a Datum project you own.
