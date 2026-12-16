# Contributing

Thanks for helping. This is an experimental project, so keep changes small and
say plainly what you tested.

## Build

You need PostgreSQL server headers (15 or newer), a C compiler, Make, and Go
1.27.4 or newer. See [installation](docs/install.md) for the details. To build
and stage an install into a throwaway directory:

```sh
make PG_CONFIG=/usr/lib/postgresql/18/bin/pg_config with_llvm=no
make PG_CONFIG=/usr/lib/postgresql/18/bin/pg_config with_llvm=no DESTDIR=/tmp/pg-connect-stage install
```

## Test

The [test guide](test/README.md) lists the checks and what each one needs.
Run the integration tests only against disposable databases, containers and
fresh keys. The live tests create objects in a real Datum project; use a
project you own.

## Ground rules

- `CREATE EXTENSION` only installs SQL functions. The worker and helper belong to the cluster and start from `postgresql.conf`. Don't blur the two.
- Never commit private keys, tokens, passwords, certificates, database volumes, or build output.
- Keep claims about platforms and production use within what you actually tested.
- Open an issue before adding a runtime setting (a `pg_connect.*` setting or helper flag).
- Treat the launch word `pgc-supervised-v1` and the status format `PGCS0001` as contracts; see [the helper contract](docs/helper-contract.md).
- Write up experiments briefly in [`docs/research/`](docs/research/README.md): what you did and what happened.

## Review a change

- For Go, use the [Google Go Style Guide](https://google.github.io/styleguide/go/guide)
  and [Go Code Review Comments](https://go.dev/wiki/CodeReviewComments).
  Give each goroutine a clear exit path. When changing a connection limit,
  trace what happens on dial failure, policy reload and shutdown.
- Run `gofmt` on the helper source directories only. From `helper/`, use
  `gofmt -w cmd internal test` to avoid rewriting downloaded code.
- For C, follow the surrounding code and the
  [PostgreSQL formatting guidance](https://www.postgresql.org/docs/18/source-format.html).
  For a status change, check the Go encoder, the C decoder, the SQL columns
  and both [test fixtures](test/supervisor/README.md#files).

## Write documentation

- Cut anything the reader does not need.
- Explain the current task first: prerequisites before steps, optional next steps after.
- Use short sentences and short paragraphs.
- Put commands near the task they perform; link to detail rather than repeat it.

## License

Contributions are under the [Unlicense](LICENSE). Only contribute material you
have the right to release that way.
