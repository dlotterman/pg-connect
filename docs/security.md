# The helper: what it may do, what it costs, how it fails

[Documentation](README.md) · [Project overview](../README.md)

This page is for an operator who decides whether to run pg-connect on PostgreSQL
servers. It answers the questions such a review asks of an extension that starts a
process: what runs, what it can touch, what it costs, how it fails, and how to check
each answer on a running server.

What was tested: Linux 6.12 on x86_64, PostgreSQL 18 and 19, against the local test
provider. The [soak test](../test/soak/README.md) and the
[lifecycle tests](research/lifecycle.md) are the evidence for the numbers below.

## What runs

- **One process per server.** With `pg_connect` in `shared_preload_libraries`, the
  postmaster starts a background worker. The worker starts one helper,
  `pg-connect-helper`, a static Go binary built without cgo. The worker restarts the
  helper when it exits, and the kernel stops the helper when the worker dies.
- **No settings on the command line.** The command line is
  `pg-connect-helper pgc-supervised-v2 --status-fd 3 --config-fd 4`. The worker sends
  the settings over descriptor 4 and reads status from descriptor 3. See the
  [helper contract](helper-contract.md).
- **No listening socket on the host.** The helper serves PostgreSQL's port only on
  its gVPC address, inside its own userspace TCP/IP stack. It reaches PostgreSQL over
  loopback. The OAuth verifier, when you turn it on, adds a Unix socket in the data
  directory.
- **Outbound traffic** goes to the Connect gateway (UDP for HTTP/3, TCP for HTTP/2),
  to DNS, and to PostgreSQL on loopback.

## What it may do

The helper confines itself after it has read its files and before the tunnel starts.
Each layer is used where the kernel offers it, and `pg_connect_resources()` reports
which ones are on:

```sql
SELECT sandbox, landlock_abi, memory_bytes, memory_limit_bytes, open_files, threads
FROM pg_connect_resources();
```

| Layer | What it allows | Kernel |
| --- | --- | --- |
| No new privileges | Nothing it runs can gain privileges. | Any |
| Not dumpable | No other process of the server's OS user can trace the helper or read its memory. That includes a PostgreSQL backend running untrusted code. | Any |
| Landlock, files | Read only: the resolver's files, `/proc/self`, and, for a setup in files, the directories of the policy and grant files. Nothing is writable or executable. A resolver file mounted on its own, as container runtimes mount `/etc/resolv.conf` and `/etc/hosts`, is allowed alone. A symbolic link allows its target's directory, such as `/run/systemd/resolve`. A plain file allows its directory, so on a host without containers the helper can read `/etc`: DHCP clients and NetworkManager replace `/etc/resolv.conf` by renaming a new file over it, and a rule on the old file would cut off DNS. | 5.13+ |
| Landlock, TCP | Connect only to PostgreSQL's port, the gateway's port and port 53. Bind only to an ephemeral port, for the loopback source of each session. Off when the OAuth verifier is on, because the issuer's keys and a proxy can be on any port. | 6.7+ |
| Landlock, scopes | No connections to abstract Unix sockets outside the helper. From Landlock ABI 7, no signals to other processes. | 6.12+ |
| seccomp | 67 system calls on x86_64, from tracing the helper through the end-to-end tests. `clone` makes threads only, never a process or a namespace. `socket` makes IP sockets only, so the helper can't open PostgreSQL's Unix socket, where `peer` authentication would let it in. `mmap` and `mprotect` never make memory executable. `kill` and `tgkill` signal only the helper itself. `prlimit64` only reads. Any other call fails with `EPERM`. A call from another architecture's ABI kills the helper. | x86_64, arm64 |

In a setup in files, keep the policy and grant files in a directory of their own,
not the data directory or `/etc/postgresql`: the helper may read everything in the
directory that holds them, so that a file replaced by an editor stays readable.
Moving the policy file to another directory starts a new helper. A setup from SQL
has no such files.

Not confined:

- UDP destinations. Neither Landlock nor the seccomp filter restricts where UDP
  goes, nor where TCP goes while the OAuth verifier is on. The gateway address in
  the settings is the only limit.
- `pg-connect-helper oauth-serve`, which runs the OAuth verifier without a tunnel,
  for tests and for installations that only want Datum login. It isn't sandboxed.
- arm64. The seccomp allowlist and Landlock rules are built for arm64 but were
  tested only on x86_64.
- FreeBSD. The helper builds and runs there without confinement. Capsicum would be
  the way to add it.

To find out whether the confinement stops the helper, turn it off and compare:
`ALTER SYSTEM SET pg_connect.sandbox = off; SELECT pg_reload_conf();`. The worker
starts a new helper. The resource ceilings below stay on.

## What it costs

Ceilings, on whatever the sandbox setting:

| Resource | Ceiling |
| --- | --- |
| Memory | 64 MiB plus 2.5 MiB per allowed session: 224 MiB at the default `max_connections` of 64. This is the Go runtime's memory limit, a target that the collector works to stay under, not a hard cap. Each session's TCP buffers inside the helper are fixed at 1 MiB each way. The limit follows `pg_connect.max_connections` without a restart. |
| Open descriptors | 2,176: one backend socket per session or dial at the largest allowed settings, and room for the tunnel. |
| OS threads | 512. Sockets use the runtime's poller, so the helper stays near the number of CPUs. |
| Core files | None. |
| OOM score | 1000: under memory pressure the kernel kills the helper before any PostgreSQL process. The worker starts a new one. |

Measured cost, from a 24-hour soak test on the final code: the local test provider,
PostgreSQL 18, Linux 6.12 on a shared 16-CPU host, with the sandbox on. The load rose
from 13 to 93 transactions per second and back over the day, and each hour also had
idle, bulk-copy, connection-pressure, live-reconfiguration and disruption phases. See
[test/soak/README.md](../test/soak/README.md).

| Measure | Result |
| --- | --- |
| Helper memory | Peak 28.4 MiB. The limit was 184 MiB at 48 sessions and 124 MiB at 24; the highest share was 22%, at 24. At rest: 20.6 MiB in the first hours, 19.7 MiB in the last. |
| Goroutines, descriptors, threads at rest | 34, 8 and about 21, the same at the end as at the start. Peaks with 48 sessions: 131, 56 and 22. |
| Helper CPU | 8% of one core on average; 35% at the peak, during bulk copies. |
| Traffic | 4.4 million transactions, 35,373 sessions, 14 GB through the tunnel. No tunnel packet dropped. |
| Load | 2,965 of 2,965 one-minute load runs succeeded, outside planned restarts and disruptions. Median latency per transaction 3.5 ms. |
| Restarts | 4 new helpers, all planned: three kills and a key rotation. Each was back within 5 seconds. |
| Status | 0 stale samples out of 17,279, taken every 5 seconds. |
| Idle | All 24 idle phases drained to 0 sessions. |
| Self-report | `pg_connect_resources()` matched the kernel's figures: median difference 0% for memory, 0 descriptors. |

One problem remained. 1 of 482 bulk rounds stalled: an upload stopped 51 bytes short
and the session hung until the client's timeout. A test that runs two copies of the
helper's TCP/IP stack in one process, with no tunnel, reproduces it under packet
loss, so it came from the userspace TCP stack, not the tunnel or the sandbox. Other
sessions were not affected. The cause was two behaviours of gVisor's TCP, and the
helper now avoids both; see
[Why bulk transfers stalled](research/gvisor-stall.md).

## How it fails

| Event | What happens | Effect on PostgreSQL |
| --- | --- | --- |
| The helper crashes or is killed | The worker starts a new helper after 1, 2, 4, 8, 16, then 30 seconds; the delay resets after 60 seconds up. Tunnelled sessions end. | None. The postmaster doesn't restart. |
| The worker dies | The kernel kills the helper. The postmaster starts the worker again after 1 second. | None. |
| Memory pressure | The kernel's OOM killer picks the helper first (OOM score 1000). | None, unless PostgreSQL itself is out of memory. |
| The gateway or network stalls | The helper reconnects. Sessions survive a short stall; TCP keepalive ends them after a long one. | None. |
| Bad settings | The helper exits with code 2 before it starts the tunnel. `pg_connect_status()` says why. | None. |
| Another server with the same key | One of them parks and waits for an operator. | None. |
| A restored copy or a promoted standby | `pg_connect.autostart` keeps it from taking the tunnel. | None. |
| `pg_upgrade` | The worker doesn't start while `pg_upgrade` runs either server, so no helper joins with the key. The upgraded server starts the tunnel by itself. | None. |
| The worker or the whole host is paused | The worker drops the status samples that went stale while it was paused and reads the next fresh one. With the local test provider, tunnelled sessions survived a pause of about 16 seconds, and a pause of 36 seconds ended them. | None. |

[Lifecycle tests](research/lifecycle.md) cover restarts, crash recovery, standbys,
copies, upgrades and a frozen host, on a real server.

## Keys and secrets

- In a setup from SQL, the device key lives in an extension table. Only a superuser
  can read it: row-level security with no policy hides it from every other role,
  `pg_dump` leaves extension tables out, and logical decoding doesn't see it.
- The key reaches the helper through descriptor 4. It is never on a command line, in
  an environment variable or in the log. A test checks the server log for it.
- The helper writes no files, apart from the OAuth verifier's socket when that is on.
  It makes no core files, and no other process can read its memory.
- The database never holds a Datum login. Registration happens outside the
  database, or from SQL output that an administrator applies.

## Build and supply chain

- The helper is one static binary, built with `CGO_ENABLED=0 -trimpath
  -buildvcs=false -ldflags=-buildid=`. Release tarballs carry GitHub build
  attestations. See [releases](releases.md).
- Its direct dependencies are connect-go (which brings quic-go), the gVisor TCP/IP
  stack, the device interface from wireguard-go, `golang.org/x/sys`, and go-jose for
  the OAuth verifier. `helper/go.mod` lists the versions.
- The build fails if test-only code, such as the test provider or test hooks, is
  linked into the production binary.

## Turn it off

- `pg_connect.enabled = off` and a restart: no worker and no helper.
- `pg_connect_stop()`, or `DROP EXTENSION pg_connect`: the helper stops; the worker
  stays and starts nothing.
