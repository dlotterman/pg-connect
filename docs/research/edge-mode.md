# Where the tunnel ends: in the server or in front of it

[Research notes](README.md) · [Documentation](../README.md)

This is a design note from December 19, 2026. Nothing in it is built or measured.
It records why pg-connect ends the tunnel inside the PostgreSQL server, which
deployments that choice doesn't fit, and what the alternative would look like.

## The choice today

The helper runs next to the postmaster and holds one device: one key, one gVPC
address, one PostgreSQL server. It dials PostgreSQL on loopback from an address
per peer rule, so `pg_hba.conf` decides who may log in. The worker starts the
helper with the server and stops it with the server.

That fits a server that stays up: a virtual machine, a container, or a dedicated
host. Nothing else has to run, and the database is the only thing on the network.

## Deployments it doesn't fit

Some deployments separate the network edge from the database process:

- **Compute that stops when idle.** A stopped server holds no device, so a peer's
  connection has nowhere to go, and nothing on the gVPC side can start the server.
  In these deployments a proxy in front of the servers accepts the connection and
  starts the server.
- **A connection proxy in front of many servers.** The proxy ends client
  connections, pools them, and routes each one to a server by database name or TLS
  server name. Clients never reach a server directly.
- **Compute that moves.** A server that is moved to another host keeps its data but
  loses its process. The helper starts again on the new host, so peers see one
  reconnect. The [soak test](../../test/soak/README.md) freezes the provider to
  measure that pause.
- **Many small servers on one host.** One helper per server costs one Go runtime
  per server. `pg_connect_resources()` reports that cost.

For the first two, the helper is in the wrong place: the device has to stay up while
the server doesn't, and the connection has to reach the proxy, not loopback.

## Edge mode, as a sketch

The same helper could run as a gateway in front of the servers:

| | In the server (today) | At the edge |
| --- | --- | --- |
| Devices per process | One | One per database |
| Configuration | The worker, from SQL or `postgresql.conf` | The platform's control plane |
| Backend dial | Loopback, from a source address per peer rule | TCP to the proxy, with the database named by port or TLS server name |
| Peer identity at the server | The loopback source address in `pg_hba.conf` | Lost at the proxy, unless the proxy passes it on, for example in a PROXY protocol header |
| Stopped server | Not reachable | The dial to the proxy starts it; the helper waits up to `setup-timeout-ms` |
| Admission by prefix, limits, the TLS check | In the helper | Unchanged, per device |
| Sandbox | Per helper | Per helper, shared by its devices |

What already fits:

- The helper dials the backend before it completes the peer's TCP handshake, within
  `setup-timeout-ms`. A proxy that starts a server on connect needs exactly that
  wait.
- Keys, policies, limits and the TLS check are per device already. Running several
  devices means several connect-go clients and several userspace stacks in one
  process.

What would change:

- A configuration source other than one database's tables, and status per device.
- A backend dial to any address the platform allows, instead of loopback only. The
  sandbox would allow those ports, not PostgreSQL's alone.
- `pg_hba.conf` can no longer tell peers apart by source address. PostgreSQL itself
  doesn't read the PROXY protocol, so the proxy would have to.

## Why not now

Edge mode gives up what pg-connect is for: a database on a private network with no
other process to run. It belongs to whoever runs the proxy tier. The helper keeps
the parts that would carry over (per-device state, a dial with a deadline, a
sandbox that takes its allowed ports from the configuration), so the option stays
open.
