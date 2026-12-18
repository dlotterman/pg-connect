# FreeBSD and Alpine Linux

[Research notes](README.md) · [Documentation](../README.md)

These are results from December 18, 2026, of a first check of pg-connect on
FreeBSD and on Alpine Linux. The goal was to find what breaks on a C library
other than glibc, on a compiler other than GCC, and on a kernel other than Linux.
Every tunnel in this check ran against the local test provider
(`helper/test/harness`), not against Datum Connect.

## What ran

| | FreeBSD | Alpine Linux |
| --- | --- | --- |
| System | FreeBSD 15.2-RELEASE amd64, in a KVM virtual machine | Alpine 3.23 amd64, in a container |
| C library and compiler | FreeBSD libc, clang 21.1 | musl 1.2, GCC 15.2 |
| PostgreSQL | 18.7 from packages (`postgresql18-server`) | 18.7 from packages (`postgresql18-dev`) |
| Helper | Cross-compiled on Linux with `GOOS=freebsd` | The static Linux release build |

On both, these passed:

- The extension and the OAuth validator module build without warnings, and
  `make installcheck` passes.
- `pg_connect_public_key()` creates the device key, and the SQL setup brings the
  tunnel up over HTTP/3 with the test provider.
- `psql` through the tunnel with `sslmode=verify-full` connects from
  `127.0.1.17` with TLS 1.3. 100 KB to the server and 1 MB back arrive whole.
- The TLS check refuses `sslmode=disable`.
- After `kill -9` of the postmaster, the helper is gone within 100 ms.
- After a restart, `pg_connect.autostart` brings the tunnel back.

On FreeBSD, HTTP/2 to the provider also worked, and every Go test package passed
when built with `GOOS=freebsd` and run in the guest.

The helper release build is a static binary (`CGO_ENABLED=0`), so musl matters
only for the C extension. The Alpine helper is the same file as on any other
Linux system.

## FreeBSD findings

### Build fixes

The C extension and the helper didn't build on FreeBSD before this check:

- `src/pg_connect.c` used `struct in6_addr` without `<netinet/in.h>`. glibc and
  musl include it from `<arpa/inet.h>`; FreeBSD doesn't.
- The OAuth validator module and the helper's OAuth server read the peer's user
  ID with `SO_PEERCRED`, which is Linux only. FreeBSD has `getpeereid()` in C
  and `LOCAL_PEERCRED` for Go.

### Source addresses need loopback aliases

Linux routes all of `127.0.0.0/8` to the loopback interface, so the helper can
connect from any `127.x.y.z` address. FreeBSD has only `127.0.0.1` on `lo0`.
Without an alias, every backend connection fails with
`bind: can't assign requested address` (`EADDRNOTAVAIL`). The helper now adds a
hint to that log line.

Every source address in the policy needs its own alias, including each one that
`pg_connect_allow()` picks from the automatic range. FreeBSD has no equivalent
of a Linux `local` route for a whole prefix. The range syntax in `rc.conf` adds a
block of addresses at boot:

```sh
sysrc ifconfig_lo0_aliases="inet 127.0.1.17-24/32"
```

### Settings messages need `MSG_EOR`

The worker sends the settings to the helper as messages on a `SOCK_SEQPACKET`
socket. On FreeBSD 15.2, the boundaries between queued messages hold only when
the sender marks the end of each record with `MSG_EOR`. Without it, three
messages of 4, 600 and 10 bytes sent before a read arrived as one message of 614
bytes. Linux kept the boundaries with or without the flag.

The effect was a lost reload. With the helper paused (`SIGSTOP`) while two
policy changes were committed, the helper read one message with a second
`PGCC0001` header in it, logged `configuration not applied`, and kept the old
policy. The worker had logged `reload_forwarded` for both. Policy changes
committed in a burst, with the helper running, didn't hit it: the helper reads
each message within about a millisecond. The worker now sends with `MSG_EOR`,
and the same test applies both changes.

### Settings messages are at most 64 KiB

FreeBSD carries at most `net.local.seqpacket.maxseqpacket` bytes as one
`SOCK_SEQPACKET` message, 65536 by default. A longer send queues the first
65536 bytes and returns that count, even with `MSG_EOR`. The contract allows
128 KiB, and Linux carries that whole.

A settings message is mostly the policy: up to 1000 rules of about 60 bytes
each in the worst case. That can pass 64 KiB. The worker now checks the length
first, and on FreeBSD reads the limit with `sysctlbyname()`:

- On a reload, it logs `reload_refused reason=too_large`, sends nothing, and the
  running helper keeps its settings. It checks before it decides whether the
  reload needs a new helper, so a change such as `pg_connect.http` doesn't stop a
  helper whose replacement couldn't be sent its settings.
- The worker records a message as sent only after the send succeeds. The next
  reload with the same settings tries again.
- On a start, it logs `could not queue helper configuration: Message too long`
  and retries.

Tests with `maxseqpacket` lowered to 600 bytes showed each case:

- A reload that was too long and also changed `pg_connect.http` was refused, and
  the same helper process stayed up and ready.
- A policy change was refused. After the limit was raised to 65536, a reload of
  the same settings reached the same helper, which applied the new rule.
- A stopped tunnel didn't start while the settings were too long, and started
  once the limit was raised.

### Other differences

- `O_NOFOLLOW` on a symlink fails with `EMLINK`, not `ELOOP`. The helper refused
  the file either way. Its message now says "is a symlink" on FreeBSD too.
- quic-go sets the IP don't-fragment bit, and so discovers the path MTU, only on
  Linux, macOS and Windows. On FreeBSD, QUIC packets stay at their initial size.
  The helper uses 1350 bytes, enough for full-size 1280-byte tunnel packets.
  The test provider uses 1280, so with the provider on FreeBSD, client messages
  over about 1200 bytes stalled. With the provider on Linux and the helper on
  FreeBSD, everything passed, and Datum's gateways run on Linux.
- The `BASIC-CLOUDINIT` virtual machine image runs `pkg upgrade` at first boot
  and waits for the network without limit. That is a property of the image, not
  of pg-connect.

## Not checked yet

- FreeBSD against Datum Connect.
- A helper built with Go on FreeBSD, rather than cross-compiled.
- PostgreSQL majors other than 18 on FreeBSD and Alpine.
- arm64 on either system.
- Sandboxing on FreeBSD would use Capsicum, which Landlock and seccomp code for
  Linux doesn't cover.

## How to repeat it

The steps that produced these results:

1. Build the helper for both systems:
   `GOOS=freebsd CGO_ENABLED=0 go build ./cmd/pg-connect-helper`, and the same
   with `GOOS=linux`. Build the test provider the same way, with
   `-modfile=go.harness.mod -tags harness ./test/harness`.
2. On FreeBSD, install `postgresql18-server`, `postgresql18-client` and
   `gmake`, and build with
   `gmake PG_CONFIG=/usr/local/bin/pg_config with_llvm=no HELPER_BUILD=no`.
   On Alpine, install `build-base` and `postgresql18-dev`, and build with
   `make PG_CONFIG=/usr/libexec/postgresql18/pg_config with_llvm=no HELPER_BUILD=no`.
3. Install the extension and the helper, add `pg_connect` to
   `shared_preload_libraries`, and run `make installcheck`.
4. Start the test provider with `--allow-key` set to the output of
   `pg_connect_public_key()`, and with `--bridge` to give a client a path into the
   tunnel. Set `pg_connect.endpoint` to the provider's address when it runs on
   another machine. Then run the [SQL setup](../configuration.md#set-up-with-sql)
   with the provider's authority, gVPC and CA file.
5. Connect with `psql` through the bridge port.
