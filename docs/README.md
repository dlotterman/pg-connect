# pg-connect documentation

[Project overview](../README.md)

## Get started

- [Installation](install.md): build from source, turn on the worker, check readiness, and uninstall.
- [Run in a container](container.md): build an image from the official PostgreSQL image, and run it.
- [Releases](releases.md): install from a release tarball, or build one.
- [First connection](first-connection.md): go from a Datum project to a working `psql` session, from a Compute workload or another machine.

## Configure and operate

- [Configuration](configuration.md): every `pg_connect.*` setting, the `register` command, file checks, and recovery when the helper or a peer goes away.
- [Authentication](authentication.md): `pg_hba.conf` rules for each peer with SCRAM, and Datum identity login over OAuth (lab only).
- [Operations](operations.md): readiness, statistics, logs, exit codes, policy changes, key rotation, revocation, and known Connect behavior.

## Understand and contribute

- [Architecture](architecture.md): processes, data path, credentials, and trust boundaries.
- [Helper contract](helper-contract.md): the launch arguments, status channel, signals, and exit codes that the worker and the helper share.
- [Helper](../helper/README.md): the Go helper's layout, build, and tests.
- [Contributing](../CONTRIBUTING.md): how to build, test, and submit a change.
- [Tests](../test/README.md): what each suite checks and what it needs.
- [Research notes](research/README.md): findings from live runs against Datum Connect, and the reasons behind the design.
- [Artwork sources](assets/README.md)

pg-connect is experimental. Each guide states what was tested. Research notes
describe individual runs and aren't a commitment about production behavior.
