# Contributing

Thank you for contributing. pg-connect is experimental, so keep changes small and
state what you tested.

## Build

You need PostgreSQL server headers (15 or later), a C compiler, Make, and Go
1.27.4 or later. For details, see [Installation](docs/install.md#prerequisites). To
build and stage an install in a temporary directory:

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
- Open a pull request to propose a change. An issue is optional.
- Treat the launch word `pgc-supervised-v2` the configuration format `PGCC0001`, and the status format `PGCS0001` as contracts; see [the helper contract](docs/helper-contract.md).
- Write up experiments briefly in [`docs/research/`](docs/research/README.md): what you did and what happened.

## Review a change

- For Go, use the [Google Go Style Guide](https://google.github.io/styleguide/go/guide)
  and [Go Code Review Comments](https://go.dev/wiki/CodeReviewComments).
  Give each goroutine a clear exit path. When changing a connection limit,
  trace what happens on dial failure, policy reload, and shutdown.
- Run `gofmt` on the helper source directories only. From `helper/`, use
  `gofmt -w cmd internal test` to avoid rewriting downloaded code.
- For C, follow the surrounding code and the
  [PostgreSQL formatting guidance](https://www.postgresql.org/docs/18/source-format.html).
  For a status change, check the Go encoder, the C decoder, the SQL columns
  and both [test fixtures](test/supervisor/README.md#files).

## Write documentation

Follow the [Google developer documentation style guide](https://developers.google.com/style).
These points matter most here:

- Put the current task first: prerequisites before steps, optional next steps after.
- Address the reader as "you", in the active voice and present tense.
- Use American spelling, serial commas, and sentence case in headings.
- Use short sentences and short paragraphs. Cut anything the reader doesn't need.
- Put commands near the task they perform. Link to detail rather than repeat it.
- State what was tested, with the version and date. Don't promise more than that.

## License

Contributions are under the [Unlicense](LICENSE). Only contribute material you
have the right to release that way.
