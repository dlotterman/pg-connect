# First connection

[Documentation](README.md) · [Project overview](../README.md)

This guide takes you from a Datum project to a working `psql` session over the
[gVPC](https://www.datum.net/docs/galactic-vpc/overview). The client is either a
[Datum Compute](https://www.datum.net/docs/compute/overview) workload or another
machine that joins the network with Datum's
[`connectd`](https://github.com/datum-cloud/connect).

Before you start, [install pg-connect](install.md), or
[build the container image](container.md). This guide sets up the tunnel with SQL,
so the only change to `postgresql.conf` is preloading the library. To keep the whole
setup in `postgresql.conf` instead, see
[Set up in postgresql.conf](configuration.md#set-up-in-postgresqlconf).

The examples use these placeholders. Replace them with your own values:

| Placeholder | Meaning |
| --- | --- |
| `my-project` | Your Datum project |
| `db1` | The name of the database's Connect device |
| `db1.datum.internal` | The name in the server's TLS certificate |
| `fd12:3456:789a::/48` | Your network's prefix |
| `fd12:3456:789a::5:0:1` | The database's device address, as `register` prints it |
| `/usr/lib/postgresql/18/bin` | Your `pg_config --bindir` |
| `PUBLIC_KEY` | The device's public key, from `pg_connect_public_key()` |

## 1. What you need in Datum

- A Datum project with Datum Connect enabled.
- A [Datum credential](configuration.md#datum-credentials) for the project: a
  service account file or an access token. Only `register` uses it, and it can
  run on another machine.
- A `ConnectGateway` with the contract `managed-network-v1` for the network
  (`default` unless you use another). If the network has none,
  `register --gateway NAME --create-gateway` creates one in
  [step 3](#3-register-the-database). The default quota is 3 gateways per project,
  so reuse one where you can.
- Room in the project's address quota. Each device takes one IPv6 address claim in
  every region of its gateway, and a gateway that `register` creates runs in every
  region (17 in one test). Compute instances need claims too.

## 2. Turn on the worker and create the key

1. Add `pg_connect` to `shared_preload_libraries` in `postgresql.conf`, and restart
   PostgreSQL. If the setting already has a list, append to it:

   ```conf
   shared_preload_libraries = 'pg_connect'
   ```

   This is the only setting that pg-connect needs in `postgresql.conf`. The worker
   starts with the server, finds no setup yet, and waits.

2. As a superuser, connect to the `postgres` database and create the extension.
   The worker reads its setup from this database. To use another one, set
   `pg_connect.database`.

   ```sql
   CREATE EXTENSION pg_connect;
   SELECT pg_connect_public_key();
   ```

   The first call creates the device key and returns its public half, 64 hex
   characters. The private key stays in the database: only a superuser can
   read it, and no function returns it.

## 3. Register the database

`register` creates a `Connector` for the public key and a `ConnectNetworkBinding`
to the network. The [Connector](https://www.datum.net/docs/connectors/overview)
represents your database in Datum, and the binding makes it a member of the network.
`register` waits for the binding to be ready, and then prints the SQL statement that
points the database at the network's gateway.

If you can't run programs outside PostgreSQL, or you already use `datumctl`, you can
[register from SQL](configuration.md#register-from-sql) instead. That path doesn't
publish a DNS name.

Run `register` on any Linux machine that has the helper and the Datum credential: your
workstation, or the database server. In this example, `datum.json` is a service
account file with mode 0600:

```sh
pg-connect-helper register --project my-project --name db1 \
    --credentials-file "$HOME/datum.json" \
    --public-key PUBLIC_KEY \
    --dns-name db1
```

`--dns-name db1` publishes `db1.datum.internal` in the network's
[private DNS](https://www.datum.net/docs/domain-dns/private-dns) zone, pointing at
the device address. Clients in the network then connect by name. The flag is
optional. Without it, clients use the address, as described in
[step 4](#4-give-postgresql-a-tls-certificate).

If the network has no gateway yet, add
`--gateway connect-gw --create-gateway --timeout 15m`. A new gateway took about 6
minutes to become ready in one test, which is longer than the default timeout of 5
minutes.

When registration succeeds, `register` prints the statement on stdout:

```sql
-- pg_connect settings for Connect device default/db1 (project my-project), ...
-- The address is fd12:3456:789a::5:0:1 (...). Re-run register if the gateway or its placement changes.
SELECT pg_connect_configure(authority => 'GATEWAY', vpc => 'NAMESPACE/NETWORK');
```

The `register: Ready` line on stderr gives the device address and the network's
routes:

```text
register: Ready: address fd12:3456:789a::5:0:1, routes fd12:3456:789a::/48,fd53::53/128; run the statement in pg_connect.database, then admit peers with pg_connect_allow()
```

Note the address, because clients connect to it. The first route is the network's
prefix.

Run the printed statement as a superuser in the `postgres` database. The values
aren't secret.

The running helper never calls the Datum API; only `register` does. If you ran
`register` on the database server, delete `datum.json` from it.

You can run `register` again with the same settings. It reuses the Connector, and
it recreates a binding stuck at `ConnectorNotFound`.

[Configuration](configuration.md#register-with-pg-connect-helper-register)
describes every `register` option.

## 4. Give PostgreSQL a TLS certificate

Clients verify the server with `sslmode=verify-full`, so the server needs a
certificate for the name clients put in `host`. With `--dns-name db1`, that is
`db1.datum.internal`. Without a DNS name, choose one of these options:

- Put the device address in the certificate
  (`subjectAltName=IP:fd12:3456:789a::5:0:1`). Clients then use
  `host=fd12:3456:789a::5:0:1`.
- Use any name in the certificate. Clients then set `host` to that name and
  `hostaddr` to the device address.

Use a certificate from your own CA. For a lab, run these commands as the
PostgreSQL OS user to create a CA and a server certificate:

```sh
install -d -m 700 /var/lib/postgresql/certs && cd /var/lib/postgresql/certs
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 365 \
    -subj "/CN=db1 CA" -keyout ca.key -out ca.crt
openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes \
    -subj "/CN=db1.datum.internal" -keyout server.key -out server.csr
printf "subjectAltName=DNS:db1.datum.internal\nextendedKeyUsage=serverAuth\n" > ext.cnf
openssl x509 -req -in server.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 365 \
    -extfile ext.cnf -out server.crt
chmod 600 server.key ca.key
```

Move `ca.key` to a safe place, because the server doesn't need it. Clients need
`ca.crt`. Turn on TLS in `postgresql.conf`, and run `SELECT pg_reload_conf()`:

```conf
ssl = on
ssl_cert_file = '/var/lib/postgresql/certs/server.crt'
ssl_key_file = '/var/lib/postgresql/certs/server.key'
```

The tunnel ends at the Connect gateway, so pg-connect refuses every peer whose
session doesn't start with TLS. See [Require TLS](configuration.md#require-tls).

## 5. Admit peers

`pg_connect_allow()` admits the peers in an IPv6 prefix. It returns the loopback
address that their sessions come from, which `pg_hba.conf` matches. A peer that
matches no prefix gets a TCP reset before PostgreSQL sees anything. The longest
matching prefix wins.

Start with the network's whole prefix:

```sql
SELECT pg_connect_allow('fd12:3456:789a::/48');   -- returns 127.0.1.17
```

Peers arrive from these source addresses:

- **A Compute instance** uses the first address of its `/96`, for example
  `fd12:3456:789a::7:0:0`.
- **A joined device** (`connectd`, another pg-connect server) uses its prefix
  plus one, for example `fd12:3456:789a::3:0:1`.

Address layouts differ between regions. In one test, an instance in a second region
was at `fd12:3456:789a:1:0:7::`, outside any `fd12:3456:789a::/96` near the first
region's instances.

For these reasons, start with the `/48`, watch which peers connect, and narrow the
rules later. The helper logs each session with the peer and the source it used:
`msg=session peer=fd12:3456:789a::7:0:0 source=127.0.1.17`.

To give one Compute workload its own login rules, admit its `/96`:

```sql
SELECT pg_connect_allow('fd12:3456:789a::7:0:0/96');   -- returns 127.0.1.18
SELECT * FROM pg_connect_peers();
```

Each new prefix gets an address that was never handed out before, so a
`pg_hba.conf` rule left over for a removed peer can't admit a new one. Changes apply
when the transaction commits, and the running helper keeps its sessions.

## 6. Allow the peers in pg_hba.conf

Create a login for the application:

```sql
SET password_encryption = 'scram-sha-256';
CREATE ROLE app LOGIN;
\password app
CREATE DATABASE app OWNER app;
```

If you can edit `pg_hba.conf`, add rules for the loopback addresses, before any
broader `host` rules, and run `SELECT pg_reload_conf()`:

```conf
hostssl app all 127.0.1.0/24 scram-sha-256
host    all all 127.0.1.0/24 reject
```

The second line rejects connections without TLS from those sources. To give
peers different rules, match their address exactly (`127.0.1.18/32`).

If you can't edit `pg_hba.conf`, the server's general `host` rules apply to
these addresses. Many servers trust `127.0.0.1`, so the helper never uses it.
For login with a Datum identity instead of a password, see
[authentication](authentication.md).

## 7. Start the tunnel and check it

Start the tunnel, and set a check that lets a busy backend notice a peer that went
away (see [when a peer disappears](configuration.md#when-a-peer-disappears)):

```sql
SELECT pg_connect_start();
ALTER SYSTEM SET client_connection_check_interval = 1000;
SELECT pg_reload_conf();
```

Check the tunnel:

```sql
SELECT * FROM pg_connect_status();
SELECT pg_connect_ready();
SELECT state, transport, address FROM pg_connect_stats();
```

When the tunnel is up, the results show the following:

- `pg_connect_status()` returns `sql` and `ready`.
- `pg_connect_ready()` returns `t`.
- `state` is `up` or `fallback`.
- `address` is the address that `register` printed.

Otherwise, the `detail` column of `pg_connect_status()` says why. See
[Troubleshooting](#10-troubleshooting).

The tunnel stays started across server restarts, on this server only. A copy
restored from a backup doesn't start it by itself. See
[Restored copies and failover](configuration.md#restored-copies-and-failover).

## 8. Connect from a Compute workload

A workload on the same network can reach the database with no extra setup.
Give it the CA certificate in a ConfigMap and the password in a Secret, and
point libpq at the database with environment variables.

This example is adapted from the workload used in the live test
(`test/live/demo-workload.yaml.tmpl`). Put the CA certificate in
`app-db-ca.yaml`:

```yaml
apiVersion: v1
kind: ConfigMap
metadata: {name: app-db-ca, namespace: default}
data:
  ca.crt: |
    -----BEGIN CERTIFICATE-----
    (the contents of ca.crt)
    -----END CERTIFICATE-----
```

Put the password in `app-db-cred.yaml`, a file that only you can read:

```yaml
apiVersion: v1
kind: Secret
metadata: {name: app-db-cred, namespace: default}
stringData: {PGPASSWORD: "the app role's password"}
```

The workload in `app-workload.yaml` runs `psql` every 30 seconds:

```yaml
apiVersion: compute.datumapis.com/v1alpha
kind: Workload
metadata: {name: app, namespace: default}
spec:
  placements:
  - name: us-central-1
    locations: [{name: us-central-1}]
    scaleSettings: {minReplicas: 1}
  template:
    spec:
      networkInterfaces:
      - {name: eth0, ipFamilies: [IPv6], network: {name: default}}
      runtime:
        class: general-purpose
        resources: {instanceType: datumcloud-d1-micro-1}
        sandbox:
          containers:
          - name: app
            image: docker.io/library/postgres:18-alpine
            command: ["sh", "-c", "while :; do psql -X -c 'select now(), inet_client_addr()'; sleep 30; done"]
            env:
            - {name: PGHOST, value: db1.datum.internal}
            - {name: PGHOSTADDR, value: "fd12:3456:789a::5:0:1"}
            - {name: PGDATABASE, value: app}
            - {name: PGUSER, value: app}
            - {name: PGSSLMODE, value: verify-full}
            - {name: PGSSLROOTCERT, value: /ca/ca.crt}
            envFrom:
            - secretRef: {name: app-db-cred}
            volumeAttachments:
            - {name: ca, mountPath: /ca}
      volumes:
      - name: ca
        configMap: {name: app-db-ca}
```

Apply the three files:

```sh
datumctl apply -f app-db-ca.yaml --project my-project
datumctl apply -f app-db-cred.yaml --project my-project
datumctl apply -f app-workload.yaml --project my-project
```

`PGHOST` is the name in the certificate, and `PGHOSTADDR` is the device address.
If `register --dns-name` published the name, omit `PGHOSTADDR`: instances already
use the network's resolver. A Compute workload in the live test connected this way.

On the server, the helper log shows `msg=session peer=... source=127.0.1.17` for
each connection, and `pg_stat_activity` shows the client as `127.0.1.17`.

In the live test, the first row arrived 22 seconds after the instance was
created, from `us-central-1` and from a second region.

## 9. Connect from another machine

Another machine joins the network with Datum's `connectd` client and then uses
any PostgreSQL client. `connectd` creates a TUN device, so it needs root (or
`CAP_NET_ADMIN`) and `/dev/net/tun` on that machine. The database server needs
neither.

Build `connectd` from the `connect-daemon` directory of
[github.com/datum-cloud/connect](https://github.com/datum-cloud/connect):

```sh
cd connect/connect-daemon
go build -trimpath -o connectd ./cmd/connectd
```

The client needs its own device, with its own key, `Connector`, and binding. Never
reuse the database's key. A client device has the same objects as a database, so
`register` can create it. The live tests created client devices from the same
manifests, but not with `register`.

```sh
pg-connect-helper register --project my-project --name laptop1 \
    --key-file "$HOME/.config/pg-connect/laptop1.key" --conf-out laptop1.conf
```

`laptop1.conf` holds the `authority` and `vpc` values, and its header comment
holds the client's `/96`. stderr gives the routes. `connectd` reads the same
key file format. Start the tunnel and leave it running:

```sh
sudo ./connectd tunnel -key-file "$HOME/.config/pg-connect/laptop1.key" \
    -authority AUTHORITY -vpc VPC \
    -allow-address CLIENT_PREFIX_96 -allow-route fd12:3456:789a::/48,fd53::53/128
```

Pass the routes exactly as `register` printed them. When `connectd` logs
`msg=attached`, connect:

```sh
psql "host=db1.datum.internal hostaddr=fd12:3456:789a::5:0:1 dbname=app user=app sslmode=verify-full sslrootcert=ca.crt"
```

The machine's own resolver does not know `datum.internal`, so `hostaddr` gives
the address. To use the name alone, send `datum.internal` queries to the
network's resolver `fd53::53` through the tunnel. This worked in a container whose
`resolv.conf` named `fd53::53`, but it hasn't been tested on a host.

In one test run, an idle `connectd` tunnel dropped after about 39 seconds, and the
gateway refused to reconnect it for about as long. The cause isn't confirmed. To
work around it, keep the tunnel busy, for example with a session that runs a query
regularly.

## 10. Troubleshooting

| Symptom | Likely cause and what to do |
| --- | --- |
| A Compute instance stays at `NetworkFailedToCreate` with a quota message, or a new binding never becomes ready | The project has used its IPv6 address claims. Remove devices or instances that you no longer need. |
| `register` keeps logging `no status yet` | Connect has not processed the binding. The wait has lasted many minutes in production. `register` waits until `--timeout`; deleting and recreating the binding later may help. |
| `register` says `no managed-network-v1 gateway` | Add `--gateway NAME --create-gateway`. |
| `register` says `several gateways serve network` | Name one with `--gateway`. |
| `register` or `status` says a gateway `can never be ready` | Connect retired the gateway's hostname, as it does when a project stops using Connect and comes back. Delete the gateway and create it again, or pass `--gateway NEW --create-gateway`, then run `register` again. |
| `register` says the connector `exists with a different public key` | Another key made that device. Use the key file it was made from, or another `--name`. |
| `pg_connect_status()` says `not_configured` | Run the `pg_connect_configure()` statement that `register` printed, in the database that `pg_connect.database` names. |
| `pg_connect_status()` says `stopped` | Run `pg_connect_start()`. |
| `pg_connect_status()` says `held` | This server isn't where `pg_connect_start()` last ran, for example after a failover or a restore. Run `pg_connect_start()` to move the tunnel here; see [Restored copies and failover](configuration.md#restored-copies-and-failover). |
| `pg_connect_status()` says `not_installed` or `no_database` | Create the extension in the database that `pg_connect.database` names, `postgres` by default. |
| `pg_connect_ready()` stays `f` and the log has `start_refused` | The helper binary fails the checks; the message names it. See [configuration](configuration.md#checks-at-every-helper-start). |
| The log has `x509: certificate signed by unknown authority` | The server has no system CA bundle. Install `ca-certificates`. |
| The log has `helper_exit ... exit_code=3 reason=credential_revoked` | Connect refuses the key: the Connector or binding is missing, or the key file is not the registered one. |
| The log has `event=parked reason=session_replaced` | Another client uses the same key. See [operations](operations.md#exit-codes-and-what-the-supervisor-does). |
| The client gets "connection refused" and `refused_no_policy` goes up | The peer's address matches no prefix in `pg_connect_peers()`. Check the helper's `refused at SYN` log line. |
| The client gets `pg-connect accepts only encrypted connections` | The client didn't start TLS. Connect with `sslmode=require` or stronger. |
| The client gets `server sent an error response during SSL exchange` | The server has `ssl = off`. See [step 4](#4-give-postgresql-a-tls-certificate). |
| The client times out | Check `state` in `pg_connect_stats()`, the `hostaddr`, and that the client's tunnel is up. |
| `no pg_hba.conf entry for host "127.0.1.17"` | Add a `hostssl` rule for that address. |
| `server certificate for "..." does not match host name` | `host` must be the name in the certificate. |
| `connectd` gets `503 Service Unavailable` after a restart | Connect still holds the previous session. In the tests, Connect refused the new one for 17 to 26 seconds after a clean stop. Wait and retry. |

For logs, exit codes, and recovery, see [Operations](operations.md).
