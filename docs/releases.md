# Releases

[Documentation](README.md) · [Project overview](../README.md)

Each release has one tarball per PostgreSQL major version, for Linux amd64. A
tarball contains the extension built for that version and the static helper binary,
which is the same in every tarball. Published tarballs are on the
[GitHub releases page](https://github.com/dlotterman/pg-connect/releases), with
SHA-256 checksums and a signed attestation that GitHub Actions built them from this
repository.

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

The modules need glibc 2.33 or later. They're built against the PGDG packages on
Debian 13, and the install test passes on Debian 12 and 13. On systems with an older
glibc or another architecture, [build from source](install.md).

## Install from a tarball

1. Download the tarball for your PostgreSQL major version, and verify its
   checksum:

   ```sh
   version=0.3.0 pg=18
   name=pg-connect-$version-pg$pg-linux-amd64
   url=https://github.com/dlotterman/pg-connect/releases/download/v$version
   curl -fLO "$url/$name.tar.gz" -fLO "$url/SHA256SUMS"
   sha256sum -c SHA256SUMS --ignore-missing
   ```

2. Optional: To verify where the tarball was built, use the
   [GitHub CLI](https://cli.github.com/):

   ```sh
   gh attestation verify "$name.tar.gz" --repo dlotterman/pg-connect
   ```

3. Copy the files into the directories that your PostgreSQL server uses:

   ```sh
   tar -xzf "$name.tar.gz" && cd "$name"
   PG_CONFIG=/usr/lib/postgresql/$pg/bin/pg_config
   sudo install -m 0755 bin/pg-connect-helper "$($PG_CONFIG --bindir)/"
   sudo install -m 0755 lib/*.so "$($PG_CONFIG --pkglibdir)/"
   sudo install -m 0644 extension/* "$($PG_CONFIG --sharedir)/extension/"
   ```

For a new installation, continue with [enabling the worker](install.md#enable-the-worker)
and [first connection](first-connection.md). If you use an earlier version, follow
the [upgrade steps](install.md#upgrade-from-an-earlier-version) after installing.

## Build the tarballs

The [release workflow](../.github/workflows/release.yml) runs these scripts. To run
them yourself, use a clean checkout and Podman:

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
no compiler or headers. To use the Debian 12 image, set `DISTRO=bookworm`. It checks that the modules load, `CREATE EXTENSION`
works, `pg_connect_version()` matches, and the worker starts the packaged
helper.

## Cut a release

1. Move the `[Unreleased]` entries in [CHANGELOG.md](../CHANGELOG.md) under the
   new version, and set the version everywhere `test/ci/check_versions.py`
   checks. A new version also needs a new SQL script and an upgrade script.
2. Merge the change to `main`. A pull request that changes the release scripts or
   workflow also builds and tests the tarballs.
3. Tag the merge commit, and push the tag:

   ```sh
   git tag -a v0.3.0 -m "pg-connect 0.3.0" && git push origin v0.3.0
   ```

   The workflow stops if the tag, the version, and the changelog disagree.
   Otherwise, it builds and tests the tarballs, attests them, and creates a draft
   release with the changelog entries as its notes.
4. Review the draft on the
   [releases page](https://github.com/dlotterman/pg-connect/releases), and publish
   it. The release isn't public until you do.
