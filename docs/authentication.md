# Authentication

[Documentation](README.md) · [Project overview](../README.md)

A peer passes two separate checks:

1. **Admission.** The helper admits the peer only if its source address is in a
   prefix admitted with `pg_connect_allow()`, or a rule of the policy file in a
   setup in `postgresql.conf`. It then connects to PostgreSQL from that prefix's
   loopback address.
2. **Login.** PostgreSQL authenticates the user as usual, with
   `pg_hba.conf` matching on that loopback address.

Admission never replaces login. This guide covers login: passwords with SCRAM, and
a Datum identity over OAuth.

## Passwords with SCRAM, per peer

Give each group of peers its own prefix. Each prefix gets its own loopback address:

```sql
SELECT pg_connect_allow('fd12:3456:789a::7:0:0/96');    -- Compute workload "reports": 127.0.1.17
SELECT pg_connect_allow('fd12:3456:789a::/48');         -- everything else: 127.0.1.18
SELECT pg_connect_allow('fd12:3456:789a::3:0:1/128');   -- a joined admin machine: 127.0.1.19
```

The addresses come from `127.0.1.17` upward, in the order you admit prefixes, and
`pg_connect_peers()` lists them. Then write `pg_hba.conf` rules for those addresses,
before any broader `host` rules:

```conf
# TYPE  DATABASE  USER     ADDRESS         METHOD
hostssl reports   reporter 127.0.1.17/32   scram-sha-256
hostssl app       app      127.0.1.18/32   scram-sha-256
hostssl all       admin    127.0.1.19/32   scram-sha-256
host    all       all      127.0.1.0/24    reject
```

- `hostssl` requires TLS. The last line rejects anything else from the
  helper's sources.
- Create the roles with `SET password_encryption = 'scram-sha-256'` and set
  their passwords with `\password`.
- Clients should use `sslmode=verify-full`, and can add
  `channel_binding=require` to tie SCRAM to the TLS session. The tests use
  both.
- pg-connect never uses `127.0.0.1`, so local connections stay distinct from
  tunnelled ones.
- If you can't edit `pg_hba.conf`, the server's general `host` rules apply to the
  loopback addresses. A SQL setup refuses sessions that don't start TLS, so a
  general `host` rule still gets only encrypted sessions through the tunnel.

A loopback address tells PostgreSQL which prefix admitted a connection. It names
one device only if the prefix covers one device: an instance's `/96`, or a joined
device's `/128`. [First connection](first-connection.md#5-admit-peers) explains
which source addresses peers use.

When you change the admitted prefixes, the helper resets sessions whose peer now
maps to a different address, so they log in again under the new rules. A peer
matches its longest prefix, so to shut a peer out, remove every prefix that covers
it. See
[cut off a peer](operations.md#cut-off-a-peer).

## Datum identity login with OAuth (PostgreSQL 18+, lab only)

> **Lab only.** The audience must be dedicated to this database. Datum does not
> offer a per-database audience yet. The only audience a lab can use today is
> the client id of Datum's own `datumctl`. With that setting, any `datumctl`
> token can log in, and that token also controls its owner's Datum account.
> Never use that setup for real data.

PostgreSQL 18 can log users in with an OAuth access token. pg-connect's
validator module, `pg_connect_oauth`, passes the token to the helper over a Unix
socket. The helper checks the signature against the issuer's keys, and checks
the issuer, audience and expiry. It returns the identity: the `email` claim, or
`sub`. `pg_ident.conf` maps that identity to a role.

### Requirements

- PostgreSQL 18 or later, with `pg_connect_oauth.so` installed. `make` builds it
  on 18+ ([installation](install.md#prerequisites)).
- `pg_connect.enabled = on`. The worker starts the helper, and the helper does
  the checking. Login works whether or not the tunnel is up.
- The server must reach the issuer over HTTPS on its normal network, not the
  gVPC. The helper uses `HTTPS_PROXY` and `NO_PROXY` from its environment if set.

### Configure

In `postgresql.conf` (restart to apply):

```conf
shared_preload_libraries = 'pg_connect'
oauth_validator_libraries = 'pg_connect_oauth'
pg_connect.oauth_issuer = 'https://auth.datum.net'
pg_connect.oauth_audience = 'AUDIENCE'            # see the warning above
#pg_connect.oauth_identity_claim = 'email'        # or 'sub'
#pg_connect.oauth_socket = '/run/postgresql/pg_connect_oauth.sock'   # only if $PGDATA is too long
#pg_connect.oauth_timeout_ms = 2000
```

In `pg_hba.conf`, for the helper's sources:

```conf
hostssl all all 127.0.1.0/24 oauth issuer="https://auth.datum.net" scope="openid email" validator=pg_connect_oauth map=datum
host    all all 127.0.1.0/24 reject
```

In `pg_ident.conf`, map identities to roles:

```conf
# MAPNAME  IDENTITY             ROLE
datum      alice@example.com    alice
datum      /^(.*)@example\.com$ \1
```

The second line maps everyone at `example.com` to the role with their user
name. Create the roles with `CREATE ROLE alice LOGIN;`; they need no password.

- The `issuer` in `pg_hba.conf` must equal the issuer's discovery document
  exactly. libpq on the client checks this too.
- An `email` identity with `email_verified: false` is refused.
- Only RS256 and ES256 tokens are accepted.
- [Configuration](configuration.md#datum-identity-login-postgresql-18) lists
  every OAuth setting and its rules.

### Clients

The client needs libpq 18 or later and a Datum access token. The lab test used
a small libpq program that hands a token to libpq through the
`PQAUTHDATA_OAUTH_BEARER_TOKEN` hook ([test/oauth/client.c](../test/oauth/client.c)).
The token came from `datumctl auth get-token`, written to a file with mode 0600
and never printed.

`psql` can also run the OAuth device flow itself if its libpq was built with
OAuth support (Debian ships that as `libpq-oauth`). That path hasn't been tested
with Datum.

### Failure handling

The validator fails closed within a fixed timeout:

- If the helper is missing, slow, or sends a malformed reply, the login is refused within
  `oauth_timeout_ms`. The server log says `pg_connect_oauth: ... (failing closed)`.
- A token the helper rejects is logged as
  `token rejected by the helper for role "alice": reason=<reason>`, for example
  `bad_signature`, `audience_mismatch`, or `expired`.
- An accepted token logs `oauth: accepted jti=<8 hex digits>`, a hash prefix of
  the token id. Tokens are never logged.

### What was tested

- On 2026-12-16, against Datum Connect in production with PostgreSQL 18 and a
  real Datum token: a valid token logged in through the tunnel; a token with a
  changed signature was refused (`bad_signature`); a server configured with
  another audience refused it (`audience_mismatch`).
- `test/e2e/oauth.sh`: login through the tunnel against a fake issuer,
  `pg_ident` mapping, and failing closed when the helper does not answer.
- `test/oauth/run.sh`: the validator module on PostgreSQL 18 and 19.

The design reasoning is in the
[design notes](research/design-notes.md#three-layers-each-with-its-own-job).
