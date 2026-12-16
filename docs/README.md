# pg-connect documentation

[Project overview](../README.md)

## Get started

- [Installation](install.md): build, install, enable the worker, check readiness, uninstall.
- [Releases](releases.md): install from a release tarball, or build one.
- [First connection](first-connection.md): from a Datum project to a working `psql`, from a Compute workload or from another machine.

## Configure and operate

- [Configuration](configuration.md): every `pg_connect.*` setting, `pg-connect-helper register`, file checks, and what happens when the helper or a peer goes away.
- [Authentication](authentication.md): `pg_hba.conf` per peer with SCRAM, and Datum identity login over OAuth (lab only).
- [Operations](operations.md): readiness and statistics, exit codes and parking, policy reload, key rotation, revocation, known Connect behaviour.

## Understand and contribute

- [Architecture](architecture.md): processes, data path, credentials and trust boundaries.
- [Helper contract](helper-contract.md): the launch, status channel, signals and exit codes between the worker and the helper.
- [Helper](../helper/README.md): the Go helper's layout, build and tests.
- [Contributor guidance](../CONTRIBUTING.md)
- [Tests](../test/README.md): what each suite checks and what it needs.
- [Research notes](research/README.md): what we learned running against Datum Connect, and why the design looks the way it does.
- [Artwork sources](assets/README.md)

The project is experimental. Each guide says what was tested. Research notes
describe particular runs, not a promise about production use.
