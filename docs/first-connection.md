# First connection

[Documentation](README.md) · [Project overview](../README.md)

This guide takes you from a Datum project to a working `psql` session over the
gVPC. The client is either a Datum Compute workload or another machine that
joins the network with Datum's `connectd`.

Install pg-connect first ([installation](install.md)). The examples use these
placeholders; replace them with your own:

| Placeholder | Meaning |
| --- | --- |
| `my-project` | Your Datum project |
| `db1` | The name of the database's Connect device |
| `db1.datum.internal` | The name in the server's TLS certificate |
| `fd12:3456:789a::/48` | Your network's prefix |
| `fd12:3456:789a::5:0:1` | The database's device address, as `register` prints it |
| `/usr/lib/postgresql/18/bin` | Your `pg_config --bindir` |

## 1. What you need in Datum

- A Datum project, and Datum Connect enabled for it.
- `datumctl`, logged in, on the machine where you run `register`. Check that
  it can read Connect objects:

  ```sh
  datumctl get connectgateways.connect.datumapis.com -n default --project my-project
  ```

- A `ConnectGateway` with the contract `managed-network-v1` for the network
  (`default` unless you use another). If the list above is empty,
  `register --gateway NAME --create-gateway` creates one in the next step.
  A project can have 3 gateways, so reuse one where you can.

## 2. Register the database

`register` creates the device key, a `Connector` for it and a
`ConnectNetworkBinding` to the network. It waits for the binding to be ready,
then writes the settings the helper needs.

Run it as the PostgreSQL OS user, so the key file belongs to that user. That
user needs `datumctl` on its `PATH`, logged in to the project:

```sh
sudo -u postgres -i
/usr/lib/postgresql/18/bin/pg-connect-helper register --project my-project --name db1 \
    --key-file /var/lib/postgresql/pg-connect.key \
    --conf-out /etc/postgresql/pg-connect.conf \
    --dns-name db1
```

`--dns-name db1` publishes `db1.datum.internal` in the network's private DNS
zone, pointing at the device address. Clients in the network then connect by
name. It is optional; without it, clients use the address (see section 3).

If the network has no gateway yet, add `--gateway connect-gw --create-gateway`.
A new gateway can take several minutes to become ready (about 6 minutes in one
test), so also raise the wait from its default of 5 minutes, for example
`--timeout 15m`.

Look for the `register: Ready` line on stderr. It gives the device address and
the network’s routes.

```text
register: Ready: address fd12:3456:789a::5:0:1, routes fd12:3456:789a::/48,fd53::53/128; set pg_connect.policy_file for the peers you admit
```

Keep the address: clients connect to it. The first route is the network's
prefix.

- The key never leaves the file (mode 0600). The running helper never calls the
  Datum API; only `register` does.
- With the same settings, `register` reuses the key and Connector. It may
  recreate a binding stuck at `ConnectorNotFound`.
- If you run it as another user, give the key to the PostgreSQL OS user
  afterwards (`chown postgres:postgres`, mode 0600). The helper refuses a key
  file that another user owns, and so does a later `register` run as that other user.

[Configuration](configuration.md#getting-authority-vpc-and-the-key-pg-connect-helper-register)
describes every `register` option.

## 3. Give PostgreSQL a TLS certificate

Clients verify the server with `sslmode=verify-full`, so the server needs a
certificate for the name clients put in `host`. With `--dns-name db1`, that is
`db1.datum.internal`. Without a DNS name, either put the device address in the
certificate (`subjectAltName=IP:fd12:3456:789a::5:0:1`; clients then use
`host=fd12:3456:789a::5:0:1`), or use any name with `hostaddr` set to the address.
Use a certificate from your own CA. For a lab, these commands make a CA and a server certificate, as the
PostgreSQL OS user:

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

Move `ca.key` somewhere safe; the server does not need it. Clients need
`ca.crt`. Turn TLS on in `postgresql.conf`:

```conf
ssl = on
ssl_cert_file = '/var/lib/postgresql/certs/server.crt'
ssl_key_file = '/var/lib/postgresql/certs/server.key'
```

## 4. Admit peers in the policy file

Each line maps a source prefix to the loopback address the helper connects to
PostgreSQL from. A peer that matches no line gets a TCP reset before
PostgreSQL sees anything. The longest matching prefix wins.

Start with the network's whole prefix:

```sh
echo 'fd12:3456:789a::/48 127.0.1.17' > /etc/postgresql/pg-connect.policy
```

The file must belong to the PostgreSQL OS user and must not be group- or
world-writable. The source must be in `127.0.0.0/8` and must not be
`127.0.0.1`.

Peers arrive from these source addresses:

- **A Compute instance** uses the first address of its `/96`, for example
  `fd12:3456:789a::7:0:0`.
- **A joined device** (`connectd`, another pg-connect server) uses its prefix
  plus one, for example `fd12:3456:789a::3:0:1`.
- Address layouts differ between regions. In one test, an instance in a second
  region was at `fd12:3456:789a:1:0:7::`, outside any `fd12:3456:789a::/96` near the
  first region's instances.

So start with the `/48`, watch which peers connect, and narrow the rules later.
The helper logs each session with the peer and the source it used:
`msg=session peer=fd12:3456:789a::7:0:0 source=127.0.1.17`.
A narrower policy could look like this:

```text
# Compute workload "app" in one region: its own login rules in pg_hba.conf
fd12:3456:789a::7:0:0/96  127.0.1.17
# everything else on the network
fd12:3456:789a::/48       127.0.1.18
```

Change the file and run `SELECT pg_reload_conf()`. The helper loads it
without a restart. A broken file keeps the old rules.

## 5. Allow the peers in pg_hba.conf

Create a login for the application:

```sql
SET password_encryption = 'scram-sha-256';
CREATE ROLE app LOGIN;
\password app
CREATE DATABASE app OWNER app;
```

Add rules for the loopback sources, before any broader `host` rules:

```conf
hostssl app all 127.0.1.0/24 scram-sha-256
host    all all 127.0.1.0/24 reject
```

The second line rejects connections without TLS from those sources. To give
peers different rules, match their source exactly (`127.0.1.17/32`). For login
with a Datum identity instead of a password, see
[authentication](authentication.md).

## 6. Enable and check

Add the settings to `postgresql.conf` and restart PostgreSQL:

```conf
shared_preload_libraries = 'pg_connect'
include '/etc/postgresql/pg-connect.conf'
pg_connect.enabled = on
pg_connect.helper_path = '/usr/lib/postgresql/18/bin/pg-connect-helper'
pg_connect.policy_file = '/etc/postgresql/pg-connect.policy'
client_connection_check_interval = 1000
```

As a superuser:

```sql
CREATE EXTENSION pg_connect;
SELECT pg_connect_ready();
SELECT state, transport, address FROM pg_connect_stats();
```

Wait for `t`. `state` should be `up` and `address` the address `register`
printed. If not, see [troubleshooting](#9-troubleshooting).

## 7. Connect from a Compute workload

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

- `PGHOSTADDR` is the device address and `PGHOST` the certificate name. With a
  name published by `register --dns-name`, drop `PGHOSTADDR` and set
  `PGHOST=db1.datum.internal`: instances already use the network's resolver.
  This was tested from a Compute workload.
- On the server, the helper log shows `msg=session peer=... source=127.0.1.17`
  for each connection, and `pg_stat_activity` shows the client as
  `127.0.1.17`.

In the live test, the first row arrived 22 seconds after the instance was
created, from `us-central-1` and from a second region.

## 8. Connect from another machine

Another machine joins the network with Datum's `connectd` client and then uses
any PostgreSQL client. `connectd` creates a TUN device, so it needs root (or
`CAP_NET_ADMIN`) and `/dev/net/tun` on that machine. The database server still
needs neither.

Build `connectd` from the `connect-daemon` directory of
[github.com/datum-cloud/connect](https://github.com/datum-cloud/connect):

```sh
cd connect/connect-daemon
go build -trimpath -o connectd ./cmd/connectd
```

The client needs its own device: its own key, `Connector` and binding. Never
reuse the database's key. `register` can make one, because a client device has the same
objects. The live tests created client devices with the same manifests, but
not with `register`:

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
network's resolver `fd53::53` through the tunnel (not tested on a host; tested
in a container whose `resolv.conf` named `fd53::53`).

In one test run, an idle `connectd` tunnel dropped after about 39 seconds,
and reconnecting was then refused for about as long. This was seen once and is
not confirmed. If it happens to you, keep the tunnel busy, for example with an
open session that runs a query now and then.

## 9. Troubleshooting

| Symptom | Likely cause and what to do |
| --- | --- |
| `register` keeps logging `no status yet` | Connect has not processed the binding. This has lasted many minutes in production. `register` waits until `--timeout`; deleting and recreating the binding later may help. |
| `register` says `no managed-network-v1 gateway` | Add `--gateway NAME --create-gateway`. |
| `register` says `several gateways serve network` | Name one with `--gateway`. |
| `register` says the connector `exists with a different public key` | Another key made that device. Use the key file it was made from, or another `--name`. |
| `pg_connect_ready()` stays `f` and the log has `start_refused` | A file or the helper fails the checks; the message names it. See [configuration](configuration.md#checks-at-every-helper-start). |
| The log has `x509: certificate signed by unknown authority` | The server has no system CA bundle. Install `ca-certificates`. |
| The log has `helper_exit ... exit_code=3 reason=credential_revoked` | Connect refuses the key: the Connector or binding is missing, or the key file is not the registered one. |
| The log has `event=parked reason=session_replaced` | Another client uses the same key. See [operations](operations.md#exit-codes-and-what-the-supervisor-does). |
| The client gets "connection refused" and `refused_no_policy` goes up | The peer's source matches no policy rule. Check the helper's `refused at SYN` log line. |
| The client times out | Check `state` in `pg_connect_stats()`, the `hostaddr`, and that the client's tunnel is up. |
| `no pg_hba.conf entry for host "127.0.1.17"` | Add a `hostssl` rule for that source. |
| `server certificate for "..." does not match host name` | `host` must be the name in the certificate. |
| `connectd` gets `503 Service Unavailable` after a restart | Connect still holds the previous session. It was refused for 17 to 26 seconds after a clean stop in the tests; wait and retry. |

[Operations](operations.md) covers logs, exit codes and recovery in more detail.
