# Live run of 0.2.0

[Research notes](README.md) · [Documentation](../README.md)

These are observations from December 18, 2026, against Datum Connect's
self-serve MASQUE path in production. They cover the SQL setup on a cloud VM, and
the parts of 0.2.0 that hadn't run against Datum Connect before: `register
--public-key`, the TLS check, `pg_connect.autostart`, and key rotation. Treat
each number as a single observation. Addresses use the example network
`fd12:3456:789a::/48`.

## A database on a cloud VM with no public address

The setup followed the guides as written:

- A VM with 2 vCPUs and 2 GB of memory, Debian 12, and no external address. It
  reached the internet only through the provider's NAT, and no inbound firewall
  rule was added.
- PostgreSQL 18.7 from the PGDG packages, and pg-connect from the 0.2.0 release
  tarball, installed as [Install from a tarball](../releases.md#install-from-a-tarball)
  describes.
- The SQL setup from [First connection](../first-connection.md). `register
  --public-key --dns-name` ran on another machine, so the Datum credential never
  reached the VM.
- A Datum Compute workload with one instance in each of `us-central-1`,
  `us-east-1`, and `us-west-1`. Every 10 seconds, each instance connected by name
  with `sslmode=verify-full`, logged in with SCRAM, and inserted a row.

What happened:

- **The first tarball didn't load on Debian 12.** Its modules needed glibc 2.38,
  because the 0.2.0 code used `strlcpy` and `strtoul`, which glibc 2.38 adds and
  renames when the modules are built on Debian 13. The modules now use
  PostgreSQL's own `snprintf` and their own number parsing, and need glibc 2.33
  again. The release build fails if a module needs a newer glibc than
  [Releases](../releases.md) states.
- **The tunnel used HTTP/3 through the NAT.** UDP to the gateway worked, and the
  helper was ready 1.6 s after `pg_connect_start()`.
- **Every region connected by name.** Each instance reached
  `db1.datum.internal` with `verify-full`, as `127.0.1.17`, and every session
  used TLS.
- **A new connection took 150 to 460 ms.** Each sample is one connection: TCP,
  TLS, SCRAM, and one insert.

  | Compute region | Samples | Median | 95th percentile |
  | --- | --- | --- | --- |
  | `us-central-1` | 28 | 150 ms | 240 ms |
  | `us-east-1` | 28 | 409 ms | 459 ms |
  | `us-west-1` | 27 | 439 ms | 460 ms |

- **A hard reset of the VM needed no action.** The VM booted 16 s after the
  reset, PostgreSQL restarted after the crash, `pg_connect.autostart` started the
  tunnel, and rows from all three regions resumed 27 to 35 s after the reset.
  Each instance missed one connection.
- **`unregister` stopped the tunnel.** Within seconds the helper exited with code
  3, and `pg_connect_status()` said `retrying` with `credential_revoked`.
- Right after `CREATE EXTENSION`, `pg_connect_status()` said `not_installed` for
  a moment, and then `not_configured`.

## Address claims and the gateway's regions

- **Each device claims an address in every region of its gateway.**
  `register --create-gateway` places a gateway in every region, 17 at the time,
  so each device took 17 IPv6 address claims.
- **The claims count against a project quota.** With four devices and five
  Compute instances, the project reached 100 claims. New Compute instances then
  stopped at `NetworkFailedToCreate` with an `AllocationFailed` quota message,
  and a new binding didn't become ready. Deleting three devices freed the
  claims, and the instances started within about a minute.
- **A binding's wait varied widely.** Bindings became ready after 2 to 39 s,
  except one that took 461 s on the same gateway.

## The SQL setup against Datum Connect

The live test's stage Q ran on PostgreSQL 18 in a container, with a `connectd`
client:

- **`register --public-key` printed the statement**, and running it configured the
  server. Registration took 7 to 45 s.
- **The TLS check refused a client without TLS.** libpq 18 with
  `sslmode=disable` showed `FATAL: pg-connect accepts only encrypted
  connections...`, and `sslmode=prefer` connected with TLS.
- **Admitting a prefix again after denying it gave a new address**,
  `127.0.1.18`, as designed, and the client then arrived from it.
- **The tunnel started by itself after a server restart**, 0.5 to 1.4 s after the
  server came back, without `pg_connect_start()`.
- **Key rotation under the same device name worked.** The steps were
  `pg_connect_rotate_key()`, `unregister`, `register` with the new public key,
  and then `pg_connect_rotate_key(true)` with the printed statement in one
  transaction.
  - Registering the new key took 12 to 52 s after `unregister`.
  - The address stayed the same in four runs, and changed to another `/96` in
    two.
  - The old tunnel stopped answering 0.6 s after `unregister` started in one run,
    and 29 s after in another.
  - In every run, the gateway answered the new helper with
    `503 Service Unavailable` for up to about 25 s after the switch, and the
    helper retried until it connected.
  - The first successful query with the new key arrived 70 to 97 s after
    `unregister` started. That includes the time to register again; it isn't a
    measure of the outage itself.
  - A client probing once a second measured the outage once: 50 s from the
    last successful query with the old key to the first with the new one.
