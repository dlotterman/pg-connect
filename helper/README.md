# pg-connect-helper

The PostgreSQL worker starts this Go process to join a Datum gVPC. It
accepts TCP connections on the assigned IPv6 address and connects each
admitted peer to PostgreSQL from the loopback address in its policy rule.
PostgreSQL handles TLS and login.

The helper is built on [connect-go](https://github.com/datum-cloud/connect-go),
Datum's Go SDK for Datum Connect. connect-go opens the tunnel to the Connect
gateway and reconnects it. The helper signs the device's `dck1` tokens and passes
one to connect-go for each connection attempt. `go.mod` pins the version, because
the SDK is a pre-release.

The helper also links the gVisor TCP/IP library into the Go binary. It handles
IP packets and TCP sessions in memory. You do not need to install a container
runtime or run PostgreSQL in a sandbox.

For deployment, start with [installation](../docs/install.md) and
[first connection](../docs/first-connection.md). For the interface between
the worker and the helper, see the [contract](../docs/helper-contract.md).

## Build and test

Run these commands from `helper/` with Podman. The first two commands need
network access. The build and tests then run offline.

```sh
./fetch-deps.sh
scripts/gocmd.sh sh -c 'go mod download && go mod download -modfile=go.harness.mod'
scripts/build.sh
scripts/test.sh
bin/pg-connect-helper --version
```

The production binary uses the public modules in `go.mod`. The test harness
uses `go.harness.mod` and a patched copy of connect-go in `third_party/`.
The build checks that the production binary contains no test hooks, token
verifier for the test provider, or test provider code.

Run `scripts/integration.sh` to exercise the helper against a local provider.
It writes results to `work/integration.out`. See the
[test guide](../test/README.md) for tests with the PostgreSQL worker and the
[research notes](../docs/research/README.md) for previous results.

When you upgrade gVisor, run `scripts/test.sh` and keep the netstack tests
passing. Two fixes depend on gVisor's internals, not its API:
`TestHandshakeTimeout` checks how the handshake deadline wakes gVisor's
forwarder, and `TestCanceledReadLeavesPackets` checks how its outbound queue
handles a canceled read. See `internal/netstack/forwarder.go` and
`tun.go`.

Format only the source directories with `gofmt -w cmd internal test`.
Formatting the entire tree can change the module cache and patched dependency.
To regenerate the status packet fixture after an intentional protocol change,
run `GOEXTRA="-e UPDATE_VECTOR=1" scripts/test.sh`.

## Choose a mode

Run `pg-connect-helper` without arguments to print usage. The worker supplies
the launch word and status socket in supervised mode.

| Mode | Purpose |
| --- | --- |
| [`register`](../docs/configuration.md#register-the-database-pg-connect-helper-register) | Enroll a device with the Datum API, optionally publish its DNS name, and print the `pg_connect_configure()` statement, or write PostgreSQL settings. |
| [`keygen`](../docs/configuration.md#register-for-a-setup-in-postgresqlconf) | Create a device key file and print its public half, for a setup in `postgresql.conf`. The worker also uses it to create the key of a SQL setup. |
| [`unregister`](../docs/configuration.md#remove-a-device-pg-connect-helper-unregister) | Delete the Connector, binding, and DNS name that `register` created. |
| `pgc-supervised-v2` | Serve the tunnel under the worker. Send startup events and statistics on descriptor 3, and take settings from descriptor 4. |
| `run` | Test the tunnel manually, with the settings as flags. SIGHUP reads the policy file again. SIGINT and SIGTERM both drain sessions. |
| [`oauth-serve`](../docs/authentication.md) | Run the OAuth verifier on a Unix socket without starting the tunnel. |
| `--version` | Print the package version. |

## Follow a connection

1. The [forwarder](internal/netstack/forwarder.go) passes a new TCP SYN to
   [HandleSYN](internal/splice/manager.go). The manager checks the destination,
   drain state and longest matching source prefix.
2. The [limiter](internal/admission/admission.go) reserves a pending dial slot,
   a global slot and a slot for the matching rule together. A refusal at
   either step resets the connection before any backend dial.
3. The manager dials PostgreSQL from the rule's loopback address and releases
   the pending slot. A failed dial resets the peer connection.
4. Under the manager lock, it checks the address and policy again. A reload
   during the dial can change the matching prefix. If the source address
   stays the same, the permit moves to the new rule. Otherwise the manager
   closes the backend connection and refuses the request.
5. The manager registers the session, completes the peer handshake and
   copies data in both directions. Session cleanup releases the remaining
   slots, including on errors and shutdown.

The forwarder allows 2112 requests in flight, enough for the largest `max_pending`. Beyond that
limit it drops SYNs silently and peers must retransmit. This differs from
an explicit refusal by the manager.

## Find the code

| Task | Start here |
| --- | --- |
| Trace startup, tunnel events, and shutdown | [main.go](cmd/pg-connect-helper/main.go), [serve.go](cmd/pg-connect-helper/serve.go), [events.go](cmd/pg-connect-helper/events.go), [shutdown.go](cmd/pg-connect-helper/shutdown.go), [device.go](cmd/pg-connect-helper/device.go) |
| Trace enrollment and DNS publication | [register.go](cmd/pg-connect-helper/register.go), [datumapi](internal/datumapi), [enroll](internal/enroll/) |
| Check flags, file permissions, or source prefixes | [config](internal/config/), [policy](internal/policy/) |
| Trace a status field from the wire to SQL | [status](internal/status/status.go), [worker](../src/pg_connect.c), [SQL](../sql/pg_connect--0.2.0.sql) |
| Follow device credentials or PostgreSQL login | [dck1](internal/dck1/) signs device credentials. [oauth](internal/oauth/) verifies user tokens. |
| Run the local provider, address changes, or OAuth fixtures | [harness](test/harness/), [addr-harness](test/addr-harness/), [fakeissuer](test/fakeissuer/), [oauthfake](test/oauthfake/) |
