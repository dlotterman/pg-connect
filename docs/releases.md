# Releases

[Documentation](README.md) · [Project overview](../README.md)

Each release has one tarball per PostgreSQL major version, for Linux amd64. A
tarball contains the extension built for that version and the static helper binary,
which is the same in every tarball. Published tarballs are on the
[GitHub releases page](https://github.com/dlotterman/pg-connect/releases). They
aren't signed, so verify the SHA-256 checksums.

## What a tarball holds

`pg-connect-<version>-pg<N>-linux-amd64.tar.gz`:

| Path | Contents |
| --- | --- |
| `bin/pg-connect-helper` | The helper: a static Go binary, no libc dependency |
| `lib/pg_connect.so` | The extension module |
| `lib/pg_connect_oauth.so` | The OAuth validator module (PostgreSQL 18 and later only) |
| `extension/` | `pg_connect.control` and SQL scripts for installation and upgrades |
| `INSTALL` | Where to copy the files |
| `MANIFEST` | Version, commit, PostgreSQL and toolchain versions, and the SHA-256 of every file |
| `LICENSE` | The Unlicense |
| `THIRD_PARTY_LICENSES` | The license texts of the Go runtime and the Go modules linked into the helper (Apache-2.0, MIT, BSD-3-Clause), generated from the binary's build information |

The modules are built against the PGDG packages on Debian 13 and need glibc 2.41 or
later. On other systems, [build from source](install.md).

## Install from a tarball

Replace the version and PostgreSQL major version with your own:

```sh
sha256sum -c SHA256SUMS --ignore-missing
tar -xzf pg-connect-0.1.2-pg18-linux-amd64.tar.gz
cd pg-connect-0.1.2-pg18-linux-amd64
PG_CONFIG=/usr/lib/postgresql/18/bin/pg_config
sudo install -m 0755 bin/pg-connect-helper "$($PG_CONFIG --bindir)/"
sudo install -m 0755 lib/*.so "$($PG_CONFIG --pkglibdir)/"
sudo install -m 0644 extension/* "$($PG_CONFIG --sharedir)/extension/"
```

For a new installation, continue with [enabling the worker](install.md#enable-the-worker)
and [first connection](first-connection.md). If you use 0.1.0 or 0.1.1, follow
the [upgrade steps](install.md#upgrade-from-010-or-011) after installing 0.1.2.

## Build a release

From a clean checkout, with Podman:

```sh
scripts/release/build.sh            # PostgreSQL 15 16 17 18 19
scripts/release/smoke.sh            # install each tarball into a clean postgres:N image
```

`build.sh` rejects uncommitted changes, including untracked files unless Git
ignores them. For a local build, set `ALLOW_DIRTY=1`. The manifest records
`dirty=yes` if the tree has changes. The tarball includes only the SQL scripts
that PGXS installs from the Makefile's `DATA` list.

The script checks that the versions agree, builds the helper once in the pinned Go
container, and builds the extension in the `localhost/pgc-sup-pg<N>` image for each
major version. Output goes to `release-output/<version>/` with a `SHA256SUMS` file.

`smoke.sh` installs each tarball into the official `postgres:N` image, which has
no compiler or headers. It checks that the modules load, `CREATE EXTENSION`
works, `pg_connect_version()` matches, and the worker starts the packaged
helper.

## Cut a release

1. Move the `[Unreleased]` entries in [CHANGELOG.md](../CHANGELOG.md) under the
   new version, and set the version everywhere `test/ci/check_versions.py`
   checks. A new version also needs a new SQL script and an upgrade script.
2. Commit, then run `build.sh` and `smoke.sh` on that commit.
3. Tag the commit `v<version>` and publish the tarballs and `SHA256SUMS`.
