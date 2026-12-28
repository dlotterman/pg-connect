# pg-connect documentation

[Project overview](../README.md)

## Get started

- [Installation](install.md): build from source, turn on the worker, check readiness, move a setup to SQL, and uninstall.
- [Run in a container](container.md): build an image from the official PostgreSQL image, and run it.
- [Releases](releases.md): install from a release tarball, or build one.
- [First connection](first-connection.md): set up the tunnel with SQL, and go from a Datum project to a working `psql` session, from a Compute workload or another machine.

## Configure and operate

- [Configuration](configuration.md): the SQL functions, the `register` command, every `pg_connect.*` setting, the setup in `postgresql.conf`, and recovery when the helper or a peer goes away.
- [Authentication](authentication.md): `pg_hba.conf` rules for each peer with SCRAM, and Datum identity login over OAuth (lab only).
- [The helper's limits](security.md): what the helper may do, what it costs, and how it fails, for an operator's review.
- [Operations](operations.md): readiness, statistics, logs, exit codes, peer changes, key rotation, revocation, and known Connect behavior.

## Understand and contribute

- [Architecture](architecture.md): processes, data path, credentials, and trust boundaries.
- [Helper contract](helper-contract.md): the launch arguments, status channel, signals, and exit codes that the worker and the helper share.
- [Helper](../helper/README.md): the Go helper's layout, build, and tests.
- [Contributing](../CONTRIBUTING.md): how to build, test, and submit a change.
- [Tests](../test/README.md): what each suite checks and what it needs.
- [Research notes](research/README.md): findings from live runs against Datum Connect, and the reasons behind the design.
- [Artwork sources](assets/README.md)

## Related Datum resources

pg-connect is built on connect-go and is part of the Datum Connect ecosystem.
[Where pg-connect fits](../README.md#where-pg-connect-fits) explains how the parts
relate.

Documentation:

- [Galactic VPC](https://www.datum.net/docs/galactic-vpc/overview): the private network that the database joins.
- [gVPC addressing](https://www.datum.net/docs/galactic-vpc/networks/addressing): how networks, locations, and instances get IPv6 prefixes.
- [Galactic](https://www.datum.net/docs/platform/galactic): the network that Datum runs gVPCs on.
- [Connectors](https://www.datum.net/docs/connectors/overview): how you connect things outside Datum to the platform.
- [Private DNS](https://www.datum.net/docs/domain-dns/private-dns): names inside a gVPC, such as `db1.datum.internal`.
- [Compute](https://www.datum.net/docs/compute/overview): run the workloads that use the database.
- [datumctl](https://www.datum.net/docs/datumctl/overview): Datum's command-line tool. pg-connect doesn't need it, but it can print an access token for `register` and deploy workloads.

Source code:

- [connect-go](https://github.com/datum-cloud/connect-go): the Go SDK that the helper uses. Datum also publishes SDKs for [Python](https://github.com/datum-cloud/connect-python) and [Node.js](https://github.com/datum-cloud/connect-node).
- [connect](https://github.com/datum-cloud/connect): the `datumctl connect` plugin and the `connectd` daemon, which join a whole machine to a gVPC.
- [galactic](https://github.com/datum-cloud/galactic): the source of Galactic.

Blog posts:

- [Meet me in the Galactic VPC](https://www.datum.net/blog/galactic-vpc-backbone)
- [Private by default](https://www.datum.net/blog/private-by-default)
- [It's not magic, it's just IPv6](https://www.datum.net/blog/ipv6-datum-compute)

---

pg-connect is experimental. Each guide states what was tested. Research notes
describe individual runs and aren't a commitment about production behavior.
