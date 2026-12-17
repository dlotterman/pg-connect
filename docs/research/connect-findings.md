# Findings from Datum Connect

[Research notes](README.md) · [Documentation](../README.md)

These are observations from running pg-connect against Datum Connect's
self-serve MASQUE path in production in December 2026:

- Connector class `connect-masque-v1`, gateway class `managed-network-v1`
- one gateway region, plus Compute instances in two regions
- PostgreSQL 18 on Linux

Connect is young and changing. Treat each number as a single observation, not
a guarantee. Addresses use the example network `fd12:3456:789a::/48`. A
statement marked *inferred* is an interpretation, not a direct observation.

## Enrollment

- **Three objects make a device.**
  - A `Connector` holds the device's Ed25519 public key (hex) and
    `classRef: connect-masque-v1`.
  - A `ConnectGateway` of class `managed-network-v1` serves the network.
  - A `ConnectNetworkBinding` ties the two to the network.

  `register` creates all three, or reuses a gateway that already exists.
- **The binding status is the whole configuration.**
  - `networkPlan.expectedPrefix` is the device's `/96`. The device address is
    that prefix plus one.
  - `networkPlan.destinationPrefixes` are the routes: the network's `/48` and
    the private resolver `fd53::53/128`.
  - `transport.authority` is the gateway host, and also the audience of the
    `dck1` token.
  - `transport.vpcSelector` is the VPC.
  - The MTU is 1280.

  There is no `status.assignedAddress` or `status.routes`, although older
  design documents expected them. The condition to wait for is
  `Ready=True reason=Authorized`.
- **Each Connector gets its own `/96`.** Recreating a binding for the same key
  gave the same `/96`. Restarting the helper (16 of 16 times) kept the same
  address.
- **Timings:**
  - A Connector is Ready within seconds.
  - A binding usually became Ready 3 to 55 s after creation.
  - A new gateway took about 6 minutes to become Ready. `minReady: 1` created
    a placement in every Location, each with its own `gw-<hash>` host. Most
    placements stayed `EndpointPending`.
- **Bindings can stall.** Twice in one day, new bindings got no status at all
  for 40 minutes or more. This hit new keys as well as reused ones, and it
  cleared by itself. `register` warns after 90 s and keeps waiting.
- **Deleting a Connector leaves its binding** at `Ready=False
  reason=ConnectorNotFound`. In two runs Connect revived the binding within a
  second once the Connector came back. In one run, during a stall, it never
  did. `register` recreates a binding that stays stuck.
- `effectivePolicyRevision` is a project-wide value, not per Connector.
- The plural `connectors` exists in two API groups. Use the full name,
  `connectors.connect.datumapis.com`.
- Connect's documentation gave default quotas of 25 Connectors and 3 gateways
  per project at the time.

## The tunnel

- **Key-signed `dck1` tokens work with system CA roots.** The gateway
  certificate is from a public CA, so images need `ca-certificates`. No server
  name or CA override was needed.
- **`connectd` and the helper share a key file format** (32 raw bytes or 64
  hex characters), so one key works for both.
- **HTTP/3 and the HTTP/2 fallback both work.** In single samples, 30
  connect-and-query rounds took 25.7 s over HTTP/3 and 27.4 s over HTTP/2.
  This isn't a throughput comparison.
- **Session replacement is immediate.** A second session with the same key
  takes over at once. The first helper sees `session_replaced`, exits 4, and
  the supervisor parks it until a reload.
- **A clean close is held for a while.** After `connectd` closed its session
  cleanly and reconnected 2 s later, the gateway answered 503 for 17 to 26 s.
  After an abrupt kill and an immediate restart, the new session was accepted
  in under a second. *Inferred:* the gateway holds a cleanly closed session for
  a drain period, but accepts a takeover of a live one.
- **The helper rarely meets that hold.** In a later test of setting changes by reload,
  the helper closed its session cleanly and a new one connected at once: 0 of 18
  restarts got 503, nor did 3 of 3 after SIGKILL. One other restart, about 8 s after a
  clean close because the key file was bad in between, met 503 for about 20 s. A
  repeat of the same steps didn't. The cause is unknown.
- **A setting that needs a new helper costs the drain time.** With no open session, the
  new helper was ready 1.6 to 2.5 s after the reload. With one busy session, the old
  helper used its whole `drain_timeout_ms` (3 s in the test) plus 0.3 s first. It
  refuses new sessions meanwhile. The default drain time is 10 s.
- **Readiness and statistics disagree briefly.** `pg_connect_ready()` turns true when
  the helper serves its address, but `pg_connect_stats()` can be NULL or say
  `connecting` for up to a second, until the next sample.
- **Idle client tunnels died.** A `connectd` tunnel with no traffic ended after
  about 39 s, then met about 38 s of 503 on reconnect. We didn't confirm
  whether `connectd` sends keepalives. The server helper, which keeps its own
  traffic, was never affected.
- **Revocation is not fast.** After a binding was deleted, the session ended
  between 4 and 57 s later. Connect's documentation said about 7 s. The client
  then gets 401: `connectd` exits 3, and the helper exits 3
  (`credential_revoked`), is retried every 30 s, and recovers by itself when
  the Connector returns.
- **A revoked client looks like silence to the server.** The server's own
  tunnel stays up, so the helper sees no event when a client goes away. With
  the old 15 s keepalive, a backend lingered about 46 s after the client's
  tunnel died. With a 5 s keepalive and a 20 s TCP user timeout it ended after
  15 s when idle and 20 s when streaming. These are now the defaults.

## Compute workloads

- **An instance sources traffic from the first address of its `/96`**, for
  example `fd12:3456:789a::7:0:0`, through gateway `fd12:3456:789a::1`. Its
  `resolv.conf` already points at `fd53::53`.
- **An instance reaches a joined device with no extra setup.** The first row
  arrived 22 s after the instance was created, over `verify-full` TLS.
- **Admission by prefix works on the real fabric.** Narrowing the policy to
  the instance's `/96` kept it working. A non-matching rule refused every
  attempt at SYN time, and each refusal was counted.
- **Regions use different address layouts.** An instance in a second region
  was at `fd12:3456:789a:1:0:7::`, which needs its own rule (or the `/48`).
  Traffic from it to a device bound through the first region's gateway
  worked.
- Adding a placement to a workload recreated the existing instance, with
  about 16 s without traffic.
- A workload can take its database password from a Kubernetes `Secret`
  through `envFrom.secretRef`.

## Private DNS

- **Instances get names automatically**
  (`<instance>.instances.datum.internal`). Connect devices get none.
- **A project can publish its own name for a device.** It's an AAAA
  `DNSRecordSet` in the network's existing private zone (`datum.internal`,
  class `private-coredns`), which `fd53::53` serves to instances and to
  joined devices. `register --dns-name` does this. No new zone or zone
  association is needed.
  - Record names are relative to the zone.
  - A new record answered within about 4 s, a changed one within 2 s, and a
    deleted one was gone within 3 s.
  - The resolver didn't serve stale data for the TTL.
- **A record set reports only `Accepted`, never `Programmed`.** Poll the
  resolver instead of waiting for a condition.
- **`verify-full` by name works** from a joined device and from a Compute
  instance, with no `hostaddr`. The name must be in the server certificate.
- **A client host needs a resolver route.** Its queries for `datum.internal`
  must go to `fd53::53` over the tunnel. Instances already do this; a
  `connectd` host doesn't by default.

## Login with a Datum identity

- Tokens from `auth.datum.net` are RS256 JWTs with a 12-hour lifetime. Their
  `aud` claim is a list.
- The PostgreSQL 18 validator (`pg_connect_oauth`) accepted a real token
  through the tunnel. It refused a tampered token (`bad_signature`) and a
  token for another audience (`audience_mismatch`). It fetched the JWKS with
  system roots.
- The test used the token's `client_id` as the audience, which is fine for a
  lab only. A per-database audience needs an OAuth client registered with
  Datum. This is an open question.
