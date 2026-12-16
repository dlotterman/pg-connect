#!/usr/bin/env bash
# Headline demo harness: a Datum Compute workload (client) inserts rows into a PostgreSQL
# database that joined the gVPC through pg-connect. Source with `. test/live/demo.sh`; no side effects.
# Needs lib.sh, a registered device pgc-live-demo-db (key secrets/demo-db.key, hard link of demodb.key),
# secrets/demo-role.pw (throwaway role password for the ephemeral lab DB, 0600).
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
DEMO=demo-db                       # lib.sh name: binding pgc-live-demo-db, key secrets/demo-db.key
DPG=$(pgname $DEMO)                # container pgc-live-pg-demo-db
DEMO_PW=$(cat "$SEC/demo-role.pw" 2>/dev/null)
DEMO_NAME=pgc-live-demo

# server: pg_up (extension, helper, policy, ssl) then db.demo cert from a throwaway CA, demo role, table, hba
demo_db_up() {
  pg_up $DEMO $DEMO 127.0.1.17
  podman exec -u root "$DPG" bash -ec '
    d=/var/lib/postgresql/certs; cd $d; rm -f *
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 2 -subj "/CN=demo CA" -keyout ca.key -out ca.crt 2>/dev/null
    openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -subj "/CN=db.demo" -keyout server.key -out server.csr 2>/dev/null
    printf "subjectAltName=DNS:db.demo\nextendedKeyUsage=serverAuth\n" > ext.cnf
    openssl x509 -req -in server.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 2 -extfile ext.cnf -out server.crt 2>/dev/null
    chown postgres:postgres *; chmod 600 server.key ca.key'
  podman cp "$DPG:/var/lib/postgresql/certs/ca.crt" "$W/demo-ca.crt"     # public CA cert only
  psql_srv $DEMO "select pg_reload_conf()" >/dev/null
  psql_srv $DEMO "create table if not exists demo_report(ts timestamptz default now(), hostname text, addrs text, dns text, note text)" >/dev/null
  psql_srv $DEMO "do \$\$ begin if not exists (select 1 from pg_roles where rolname='demo') then create role demo login; end if; end \$\$" >/dev/null
  psql_srv $DEMO "alter role demo password '$DEMO_PW'" >/dev/null
  psql_srv $DEMO "revoke all on demo_report from demo; grant insert on demo_report to demo" >/dev/null
}
dq() { psql_srv $DEMO "$1"; }            # superuser query on the demo database server
# control client: connectd tunnel from container pgc-live-cli-demo-cli (binding pgc-live-demo-cli)
demo_cli_up() { mk_connector demo-cli >/dev/null; mk_binding demo-cli >/dev/null; wait_binding demo-cli 600 && cli_up demo-cli && cli_wait demo-cli 180; }
demo_cpsql() { # query -> as role demo is insert-only, so use postgres (password live) for the control select
  podman exec -e PGPASSWORD=live -e PGCONNECT_TIMEOUT=${CT:-15} "$(cliname demo-cli)" psql -X -qAt -v ON_ERROR_STOP=1 \
    "host=db.demo hostaddr=$DB_ADDR port=5432 user=postgres dbname=postgres sslmode=verify-full sslrootcert=/ca/demo-ca.crt channel_binding=require" -c "$1"
}
# manifests: secret (role password) and workload, rendered from test/live/demo-workload.yaml.tmpl
cm() { # name key file -> ConfigMap (public data only)
  python3 -I - "$@" <<'PY' | apply_yaml
import sys, json
n, k, f = sys.argv[1:4]
print(json.dumps({"apiVersion": "v1", "kind": "ConfigMap", "metadata": {"name": n, "namespace": "default"}, "data": {k: open(f).read()}}))
PY
}
demo_apply() { # db_addr  [extra placements via PLACEMENTS="us-central-1 us-east-1"]
  local addr=$1 locs; locs=""
  for l in ${PLACEMENTS:-us-central-1}; do locs="$locs  - name: $l
    locations: [{name: $l}]
    scaleSettings: {minReplicas: 1}
"; done
  apply_yaml <<Y
apiVersion: v1
kind: Secret
metadata: {name: $DEMO_NAME-cred, namespace: default}
stringData: {PGPASSWORD: "$DEMO_PW"}
Y
  cm $DEMO_NAME-ca ca.crt "$W/demo-ca.crt"
  cm $DEMO_NAME-script loop.sh "$ROOT/test/live/demo-loop.sh"
  python3 -I - "$addr" "$DEMO_NAME" "$ROOT/test/live/demo-workload.yaml.tmpl" "$locs" <<'PY' | apply_yaml
import sys
addr, name, tmpl, locs = sys.argv[1:5]
print(open(tmpl).read().replace("@DB_ADDR@", addr).replace("@NAME@", name).replace("@PLACEMENTS@\n", locs))
PY
}
demo_cleanup() {
  dc delete workloads.compute.datumapis.com $DEMO_NAME --wait=false 2>&1
  dc delete secret $DEMO_NAME-cred 2>&1; dc delete configmap $DEMO_NAME-ca $DEMO_NAME-script 2>&1
}
