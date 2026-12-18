# Design: run pg-connect from SQL without a superuser

[Research notes](README.md) · [Documentation](../README.md)

Status: built on 2026-12-18 for 0.3.0. See [Results](#results).

## Goal

After a superuser installs pg-connect, an administrator who isn't a superuser runs
it from SQL alone: registration, setup, peers, start, stop, and key rotation. That
administrator doesn't need a shell on the server, the `pg-connect-helper` program,
or a Datum login on the server.

0.2.0 already does most of this for a superuser. Two gaps remain:

- **Privileges.** A superuser can grant `EXECUTE` on the functions, and the grantee
  then manages the tunnel. Two of the functions let the grantee weaken settings that
  only a superuser should weaken.
- **Registration.** `pg-connect-helper register` runs outside PostgreSQL and needs
  a Datum login there. It's the only step that isn't SQL.

## Privileges

The functions are revoked from `PUBLIC`. They write the tables directly, so a role
with `EXECUTE` needs no grant on the tables, and still can't read the private key.
A superuser delegates with plain `GRANT`, the way other extensions do it:

```sql
CREATE ROLE tunnel_admin NOLOGIN;
GRANT EXECUTE ON FUNCTION pg_connect_public_key(), ... TO tunnel_admin;
```

The extension doesn't create the role. Roles belong to the cluster, and
`DROP EXTENSION` wouldn't remove one.

### What a delegate can do that a superuser should decide

| Function | Risk | 0.3.0 |
| --- | --- | --- |
| `pg_connect_allow(prefix, source)` with `source` | The delegate picks any loopback address, such as one with a `trust` rule in `pg_hba.conf`. Peers then log in without a password. | Only a superuser passes `source`. |
| `pg_connect_configure(require_tls => false)` | Peers may send passwords and data in the clear to the Connect gateway. | Only a superuser turns the TLS check off. A delegate can turn it on. |
| `pg_connect_configure(authority, vpc)` | The tunnel joins another gateway. The device token's audience is the gateway's host, so another gateway can't replay it to the real one. A delegate could still make the server send QUIC packets to any host. | Allowed. Platforms that limit outbound traffic do it in the network. |
| `pg_connect_allow(prefix)`, `pg_connect_deny(prefix)` | Admission decides who reaches PostgreSQL's login, not who logs in. | Allowed. |
| `pg_connect_start()`, `pg_connect_stop()`, `pg_connect_rotate_key()` | Availability of the tunnel. | Allowed. |

Without `source`, `pg_connect_allow()` hands out addresses from `127.0.1.17` to
`127.0.255.254` and never the same one twice. A delegate can still admit peers to
every `pg_hba.conf` rule that matches an address in that range: their databases,
users, login methods and certificate checks. The guide therefore asks for one rule
across the whole range, privileged mappings outside it, and a review of the rules
before granting `pg_connect_allow()`. It also treats the gateway functions and the
admission functions as separate grants.

The checks use `superuser()`, so they hold even for a role with `CREATEROLE` or
membership in `pg_write_all_data`. On a platform where customers aren't superusers,
the platform's own superuser makes these two choices.

## Registration from SQL

Datum Connect needs two objects for each server: a `Connector` with the device's
public key, and a `ConnectNetworkBinding` that joins it to a network through a
gateway. The binding's status then names the gateway authority and the gVPC.

Two functions replace `register` for this path. Neither talks to Datum: the
administrator applies the objects with `datumctl` or the Datum portal, from any
machine where they're logged in.

```sql
-- Prints the Connector and the binding, as YAML documents of JSON.
SELECT pg_connect_registration(name => 'db1', gateway => 'my-gateway');
```

```sh
psql -Atc "SELECT pg_connect_registration('db1', 'my-gateway')" | datumctl apply -f - --project my-project
datumctl get connectnetworkbindings db1 --project my-project -o json > db1-binding.json
```

```sql
-- Reads a Ready binding and sets the gateway and gVPC. Returns the device's address.
SELECT pg_connect_configure_from(pg_read_file(...)::jsonb);   -- or paste the JSON
```

- `pg_connect_registration(name, gateway, network => 'default', namespace =>
  'default', public_key => NULL)` uses the device's public key, and creates it on
  first use. For a rotation, pass `public_key => pg_connect_rotate_key()` and a new
  name.
- The objects carry the label `app.kubernetes.io/managed-by: pg-connect`, as the
  ones `register` makes do, so `unregister` still recognizes them.
- `pg_connect_configure_from(binding jsonb)` applies the same checks as `register`:
  the fields it reads have the JSON types `register` decodes, the binding is
  `Ready`, its status covers its current spec, the transport is MASQUE, and the
  authority, gVPC and prefix are present. It then calls `pg_connect_configure()`,
  so a delegate needs `EXECUTE` on both.
- `pg_connect_configure()` and `pg_connect.authority` check the authority the way the
  helper does: `host[:port]`, no scheme, path, user or query, and a port from 1 to
  65535. In 0.2.0 they refused only blanks and control characters, so a value such as
  `gw.example/path` replaced a running helper with one that refused to start.
  `register` uses the helper's checks too.
- The functions are written in SQL and PL/pgSQL. They add no dependency.

Not covered in 0.3.0: creating a gateway, and the private DNS record that
`register --dns-name` makes. Both stay in `register`.

## Tests

- Supervisor test `sql_delegate`: a role with `EXECUTE` on every function sets up
  and runs the tunnel. It can't pass `source`, can't turn the TLS check off, and
  can't read the tables.
- Contract file `test/contract/binding-changes.json`: changes to the Ready binding
  that both `register` (Go test) and `pg_connect_configure_from()` (supervisor test)
  must refuse, such as a path or a bad port in the authority and fields of the
  wrong JSON type, and a few that both must accept.
- Supervisor test `sql_registration`: the manifests match the ones `register`
  makes, field for field, a refused binding leaves the running helper alone, and
  `pg_connect_configure_from()` accepts a Ready binding
  and refuses a binding that isn't Ready, is stale, or lacks a field.
- Live test stage Q: register with `datumctl apply` and configure from the binding,
  instead of `register --public-key`.

## Results

Against Datum Connect on PostgreSQL 18, on 2026-12-18 (`test/live/run.sh` stage Q),
a role with `EXECUTE` on the functions and no other privilege did the following:

- `pg_connect_registration()` printed objects that `datumctl apply` accepted. On a
  gateway that was already Ready, the binding was Ready 6.2 s after the apply.
- `pg_connect_configure_from()` took the binding as `datumctl get -o json` printed
  it, and returned the address the tunnel then used.
- The tunnel was ready 2.3 s after `pg_connect_start()`, and the first query through
  it succeeded 1.1 s later.
- The role couldn't pass `source` or turn the TLS check off.
- `pg-connect-helper unregister` removed the objects that the SQL function made,
  because they carry its label.
