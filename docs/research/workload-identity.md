# Workload identity and pg-connect

[Research notes](README.md) · [Documentation](../README.md)

A desk study from December 28, 2026, with one live check. It asks whether
pg-connect can use Datum's workload identity, which admits a workload to a
network by its platform's token instead of a `Connector` key, and what that
would take.

**Summary.** It doesn't fit the server: an address tells pg-connect nothing about
who sent the packet. It can fit the client side. A workload that joins with its
token can then log in to PostgreSQL with a token from the same issuer, through the
OAuth validator that pg-connect already ships. That combination needs nothing new
from Datum. To build it, the validator has to accept more than one issuer.

## What Datum built

The sources are Galactic's design
[`docs/designs/masque/workload-identity.md`](https://github.com/datum-cloud/galactic/blob/main/docs/designs/masque/workload-identity.md),
last changed on December 23, 2026, and the API types in Datum's control plane.

- **Two new resources.** A `WorkloadIdentityIssuer`
  (`iam.miloapis.com/v1alpha1`, cluster-scoped) names an OIDC issuer that a project
  trusts. A `NetworkAccessRule` (`networking.datumapis.com/v1alpha`) names a
  network and an issuer, and lists the claims a token must carry
  (`claims: [{path, operator: In, values}]`).
- **Off by default.** The gateway's token admission and the control plane's
  delivery of the settings both sit behind flags that are off by default.
- **The token.** A JWT with a token ID (`jti`), and an audience that names the
  gateway and the project: `https://<gateway host>/projects/<project UID>`. A
  token without a token ID is refused. The token ID is held while its session
  lives and released when it ends, so a copy can't join beside a live session.
  It is recorded per gateway process.
- **The address.** Each session takes a `/112` from a pool the network is granted
  once, starting at a random place in the pool. An address is held back for a
  minute after its session ends, then reused. "Addresses carry no identity": no
  API maps an address back to the token that joined with it, and a rule can't
  pick the pool.
- **The deadline.** The token's expiry is the session's deadline, checked on
  every packet. An issuer's tokens live a day at most. Revoking the issuer, one of
  its keys, a required claim or a rule ends the affected sessions at their next
  5-second refresh.
- **Places.** A gateway process serves 64 sessions, `Connector`s and workloads
  together. By default it admits at most 32 workloads, and 16 from one project. A
  workload refused for want of a place gets 503 and is asked to retry in 30 s.
- **Device proof.** A device can bind its session to a key it holds (RFC 9729,
  ECDSA P-256 over the TLS exporter), so a copied token is no use on its own.

Datum Compute doesn't issue tokens to its instances yet. An instance metadata
service and identity federation are open proposals
([enhancements#978](https://github.com/datum-cloud/enhancements/issues/978),
[#960](https://github.com/datum-cloud/enhancements/issues/960)). A network
identity that workloads keep across sessions is proposed in
[#961](https://github.com/datum-cloud/enhancements/issues/961).

## Live check

Creating a `WorkloadIdentityIssuer` from a project member's account was refused
with `Forbidden`: the resource is cluster-scoped, and a project role doesn't
reach it. Nothing was created, so admission with a token wasn't tried live.

## Why it doesn't fit the server

pg-connect admits a peer by its source prefix and maps it to a loopback address
that `pg_hba.conf` matches. That works because a `Connector`'s address is
stable and belongs to one key. With workload identity:

- The server's own address would change at every session, and the session would
  end when the token expires. Clients would have nothing stable to dial. Private
  DNS follows a binding, not a session.
- A peer's address says which pool it came from, not which workload. Any two
  workloads that pass the same rule share the pool, so a prefix can't tell them
  apart, and an address reused after a minute can belong to someone else.

The server keeps its `Connector` key. That is the right identity for a long-lived
server, and the gateway still admits it with single-use `dck1` tokens.

## Options for clients

| Option | What it takes | What it gives |
| --- | --- | --- |
| A. Join with a workload token, then log in with an OAuth token from the same issuer | A validator that accepts several issuers (below). Nothing from Datum. | The network admits the workload by its token; PostgreSQL authenticates the role by a token from the same issuer. |
| B. One network per role | A network and a rule for each group of clients. | Source prefix stands for a group. Coarse, and networks are a scarce resource. |
| C. Proof inside the tunnel, per `/112` | A new protocol between the client and the helper. | Identity per address, but pg-connect would carry its own auth protocol. Rejected. |
| D. A stable address per identity from Datum | Upstream work (enhancements#961). | Prefix admission as it works today. Not available. |

Option A keeps each check where it belongs: Datum decides who may reach the
network, and PostgreSQL decides who may log in as which role. The token a client
presents to PostgreSQL is a bearer token, so the usual rules for OAuth with
PostgreSQL apply: TLS on, short lifetimes, and an audience for the database.

## Proposed change: several issuers in the OAuth validator

Today the helper's validator trusts one issuer, set by `pg_connect.oauth_issuer`.
PostgreSQL 18 already lets each `pg_hba.conf` line name its own issuer, and a
validator can read that line's issuer during login. A version 2 of the request
from the module to the helper would carry the line's issuer, and the helper
would keep a list of trusted issuers, each with its own audience and identity
claim. A token is checked only against the issuer its `pg_hba.conf` line names.
That changes section 7 of the [helper contract](../helper-contract.md), the C
module, the helper's settings, and the tests. It isn't built.
