# Local helper tests, 2026-12-08

This run used a local test provider on one host with rootless Podman. It
included an experimental connect-go 0.2 build that has since been removed.
For current instructions see the [helper guide](../../helper/README.md).
For later live tests see [Connect findings](connect-findings.md).

## Build and checks

Formatting, vet and race tests passed, including the userspace TCP SYN handler,
device token verifier and the OAuth tests with test hooks enabled.
The integration suite passed 80 of 80 checks on the main build. A smaller
suite passed 17 of 17 checks on the experimental build, covering startup,
status packets, a database connection and shutdown.

The vulnerability scan used govulncheck v1.10.0 with the 2026-12-04
database. It found no vulnerabilities in the main build's source or
binary, or in the experimental binary. These results apply to that run.

## What the integration suite observed

| Scenario | Result |
| --- | --- |
| Invalid launch | All 13 cases exited 2 without writing to descriptor 3. Cases included a wrong launch word, invalid flags, conflicting credentials, unsafe file modes and duplicate prefixes. |
| Startup | The stand-in supervisor saw `S`, then `R`, then consecutive status packets. It decoded the address as `fd00:0:1::1`. |
| PostgreSQL login | SCRAM with `sslmode=verify-full` and `channel_binding=require` used TLS 1.3. PostgreSQL saw `127.0.1.17`. The wrong hostname failed verification. |
| Unknown source | The peer saw a reset in 1 ms. The backend connection count stayed at four. |
| Per-rule limit of two | The third connection from peer A got a reset in 1 ms. Peer D could still connect. Closing sessions freed the slots for A. |
| Policy reload | Remapping A reset its session and left D connected. A reconnected from the new source and HBA rejected it. A malformed file kept the old generation. Removing D's only matching rule closed its session. |
| Tunnel reconnect | A 400,000-row COPY of about 42 MB finished after a reconnect. Its SHA-256 matched the direct copy. |
| Graceful shutdown | A four-second session finished. The helper refused a new connection and exited 0 after 3.8 seconds. |
| Drain timeout | With a 1.5-second drain limit, the helper reset a 120-second session and exited 0 after 2.2 seconds. |
| Revocation and stack failure | Two credential refusals led to exit 3 with a final revoked sample. Closing the network stack through a test hook led to exit 5. |
| Logs | Checks found no grant token, device token or private key seed in the helper log. |

Unit tests simulated descriptor exhaustion by injecting errors. The suite
did not measure sustained throughput, memory use or goroutine leaks.
See [design notes](design-notes.md#address-changes-and-dead-peers) for
address changes and client timeouts.
