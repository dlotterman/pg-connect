# Shared helpers for test/live/run.sh and torture.sh (sourced; no side effects).
# Model: self-serve Datum Connect (Connector + ConnectGateway + ConnectNetworkBinding),
# dck1 key tokens, system CA roots. No grants, no SNI/CA overrides.
ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
SEC="$ROOT/test/live/secrets"; W="$ROOT/test/live/work"
mkdir -p "$W"; mkdir -p -m 0700 "$SEC"
PROJECT=${PROJECT:?set PROJECT to a Datum project you own, e.g. PROJECT=my-project}
GATEWAY=${GATEWAY:-pgc-live}
IMG=${IMG:-localhost/pgc-sup-pg18:oauth}
CONNECTD=${CONNECTD:-$W/connectd}      # build: see test/live/README or torture.sh header
PFX=pgc-live
fails=0
check() { if eval "$2"; then echo "PASS  $1"; else echo "FAIL  $1"; fails=$((fails+1)); fi; }
ts() { date -u +%H:%M:%S; }
now() { date +%s.%N; }
since() { python3 -I -c "import sys;print(round(float(sys.argv[2])-float(sys.argv[1]),1))" "$1" "$(now)"; }

DATUMCTL=${DATUMCTL:-datumctl}
dc() { "$DATUMCTL" "$@" --project "$PROJECT"; }
# reg register|unregister ...  -- the helper's own enrollment, with a datumctl token on stdin.
# REGWRAP runs it with the network settings the Datum API needs here (empty: none).
reg() {
  local cmd=$1; shift
  "$DATUMCTL" auth get-token | ${REGWRAP:-} "$ROOT/helper/bin/pg-connect-helper" "$cmd" \
    --project "$PROJECT" --token-file - "$@"
}

# ---- key material (hex Ed25519 seed, 0600; the same file works for connectd and our helper) ----
gen_key() { # name -> secrets/name.key (seed) and name.pub (public key hex); never printed
  local n=$1
  [ -s "$SEC/$n.key" ] && return 0
  (umask 077; python3 -I - "$SEC" "$n" <<'PY'
import os, subprocess, sys
d, n = sys.argv[1:3]
seed = os.urandom(32)
der = bytes.fromhex("302e020100300506032b657004220420") + seed
pub = subprocess.run(["openssl", "pkey", "-inform", "DER", "-pubout", "-outform", "DER"],
                     input=der, capture_output=True, check=True).stdout[-32:]
open(f"{d}/{n}.key", "w").write(seed.hex() + "\n")
open(f"{d}/{n}.pub", "w").write(pub.hex() + "\n")
PY
  )
}

# ---- control plane ----
apply_yaml() { dc apply -f - ; }
mk_connector() { # name  (key secrets/<name>.key/.pub must exist; name without the pgc-live- prefix)
  gen_key "$1"
  apply_yaml <<Y
apiVersion: connect.datumapis.com/v1alpha1
kind: Connector
metadata: {name: $PFX-$1, namespace: default, labels: {app: pgc-live}}
spec: {publicKey: "$(cat "$SEC/$1.pub")", classRef: connect-masque-v1}
Y
}
mk_connector_pub() { # name public_key_hex  (the private key stays where it was made)
  apply_yaml <<Y
apiVersion: connect.datumapis.com/v1alpha1
kind: Connector
metadata: {name: $PFX-$1, namespace: default, labels: {app: pgc-live}}
spec: {publicKey: "$2", classRef: connect-masque-v1}
Y
}
mk_binding() {
  apply_yaml <<Y
apiVersion: connect.datumapis.com/v1alpha1
kind: ConnectNetworkBinding
metadata: {name: $PFX-$1, namespace: default, labels: {app: pgc-live}}
spec: {connectorRef: $PFX-$1, gatewayRef: $GATEWAY, networkRef: default}
Y
}
mk_gateway() {
  apply_yaml <<Y
apiVersion: connect.datumapis.com/v1alpha1
kind: ConnectGateway
metadata: {name: $GATEWAY, namespace: default, labels: {app: pgc-live}}
spec:
  contractVersion: managed-network-v1
  networkRef: default
  placement:
    locationSelector:
      matchExpressions: [{key: topology.datum.net/region, operator: Exists}]
    availability: {minReady: 1}
Y
}
rm_binding() { dc delete connectnetworkbindings.connect.datumapis.com "$PFX-$1" --wait=false 2>&1; }
rm_connector() { dc delete connectors.connect.datumapis.com "$PFX-$1" --wait=false 2>&1; }
cond() { # kind name type -> status of that condition
  dc get "$1" "$2" -o jsonpath="{.status.conditions[?(@.type==\"$3\")].status}" 2>/dev/null
}
wait_cond() { # kind name type timeout_s -> seconds waited on stdout, rc 1 on timeout
  local t0; t0=$(now)
  while [ "$(cond "$1" "$2" "$3")" != True ]; do
    [ "$(python3 -I -c "import sys;print(float(sys.argv[1])-float(sys.argv[2])>float(sys.argv[3]))" "$(now)" "$t0" "$4")" = True ] && return 1
    sleep 3
  done
  since "$t0"
}
wait_binding() { wait_cond connectnetworkbindings.connect.datumapis.com "$PFX-$1" Ready "${2:-600}"; }

# load_binding name -> B_AUTH B_VPC B_ADDR B_PFX96 B_ROUTES B_NET B_LOC B_MTU (from status; keys never involved)
load_binding() {
  eval "$(dc get connectnetworkbindings.connect.datumapis.com "$PFX-$1" -o json | python3 -I -c '
import json, sys, ipaddress
o = json.load(sys.stdin); s = o["status"]
t = s.get("transport", {}); p = s.get("networkPlan", {})
pfx = p.get("expectedPrefix", "")          # the authority-assigned /96 (no assignedAddress in managed-network-v1)
a = str(ipaddress.ip_network(pfx).network_address + 1) if pfx else ""   # the client uses prefix+1
routes = p.get("destinationPrefixes", [])  # includes the private DNS resolver fd53::53/128
net = next((r for r in routes if not r.endswith("/128")), "")  # the network prefix, e.g. a /48
for k, v in (("B_AUTH", t.get("authority", "")), ("B_VPC", t.get("vpcSelector", "")), ("B_ADDR", a), ("B_PFX96", pfx),
             ("B_ROUTES", ",".join(routes)), ("B_NET", net), ("B_LOC", s.get("location", "")), ("B_MTU", p.get("mtu", "")), ("B_REV", s.get("effectivePolicyRevision", ""))):
    print(f"{k}={v!r}")
')"
}

# ---- containers (no HTTP proxy: MASQUE is dialled directly, UDP/443 for h3, TCP/443 for h2) ----
# The pg18 test image ships no CA bundle (/etc/ssl/certs has 2 entries), and the helper/connectd verify the gateway's
# public (Let's Encrypt) certificate against system roots, so mount the host bundle where Go looks first.
SYSCA=${SYSCA:-/etc/ssl/certs/ca-certificates.crt}
RUN=(podman run -d --http-proxy=false -v "$SYSCA:/etc/ssl/certs/ca-certificates.crt:ro")
pgname() { echo "$PFX-pg-$1"; }
cliname() { echo "$PFX-cli-$1"; }
psql_srv() { podman exec "$(pgname "$1")" psql -X -qAt -U postgres -c "$2"; }   # local socket, as superuser
pstat() { psql_srv "$1" "select $2 from pg_connect_stats()"; }
ready() { [ "$(psql_srv "$1" 'select pg_connect_ready()' 2>/dev/null)" = t ]; }
wait_resources() { # name -> rc 0 once pg_connect_resources() has a sample (the helper reports every few seconds)
  for i in $(seq 50); do [ "$(psql_srv "$1" 'select sandbox is not null from pg_connect_resources()' 2>/dev/null)" = t ] && return 0; sleep 0.2; done; return 1; }
wait_pg() { for i in $(seq 120); do podman exec "$(pgname "$1")" pg_isready -q -U postgres 2>/dev/null && return 0; sleep 0.5; done; return 1; }
wait_ready() { # name [timeout_s] -> seconds on stdout; rc 1 on timeout
  local t0; t0=$(now)
  until ready "$1"; do
    [ "$(python3 -I -c "import sys;print(float(sys.argv[1])-float(sys.argv[2])>float(sys.argv[3]))" "$(now)" "$t0" "${2:-120}")" = True ] && return 1
    sleep 0.2
  done
  since "$t0"
}

# pg_box name [sql]  -- a PostgreSQL container with pg_connect built and installed, TLS, pg_hba and a
# password; preloaded but not yet set up. With "sql", the helper is installed next to postgres (the default
# helper_path); otherwise in /usr/local/lib/pg-connect.
pg_box() {
  local n=$1 c; c=$(pgname "$n")
  podman rm -f -t 5 "$c" >/dev/null 2>&1 || true
  "${RUN[@]}" --name "$c" -e POSTGRES_PASSWORD=live -v "$ROOT:/repo:ro" "$IMG" >/dev/null
  wait_pg "$n"; sleep 1
  podman exec -u root -e MODE="${2:-}" "$c" bash -ec '
    rm -rf /build && mkdir /build && cp -r /repo/Makefile /repo/pg_connect.control /repo/src /repo/sql /build/
    cd /build && make -s -j1 with_llvm=no HELPER_BUILD=no >/dev/null
    if [ "$MODE" = sql ]; then make -s with_llvm=no HELPER_BUILD=no HELPER=/repo/helper/bin/pg-connect-helper install >/dev/null
    else make -s with_llvm=no HELPER_BUILD=no install >/dev/null
      install -d -o root -m 0755 /usr/local/lib/pg-connect
      install -o root -m 0755 /repo/helper/bin/pg-connect-helper /usr/local/lib/pg-connect/pg-connect-helper; fi
    d=/var/lib/postgresql/certs; mkdir -p $d; cd $d
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 2 -subj "/CN=live CA" -keyout ca.key -out ca.crt 2>/dev/null
    openssl req -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -subj "/CN=db.live" -keyout server.key -out server.csr 2>/dev/null
    printf "subjectAltName=DNS:db.live\nextendedKeyUsage=serverAuth\n" > ext.cnf
    openssl x509 -req -in server.csr -CA ca.crt -CAkey ca.key -CAcreateserial -days 2 -extfile ext.cnf -out server.crt 2>/dev/null
    chown postgres:postgres *; chmod 600 server.key ca.key
    install -d -o postgres -m 0700 /var/lib/postgresql/pgc'
  podman cp "$c:/var/lib/postgresql/certs/ca.crt" "$W/$n-ca.crt"
  podman exec -u postgres "$c" bash -ec "cat > \$PGDATA/pg_hba.conf <<HBA
local   all all                trust
hostssl all all 127.0.1.0/24  scram-sha-256
host    all all 0.0.0.0/0      reject
HBA"
  psql_srv "$n" "alter system set shared_preload_libraries = 'pg_connect'" >/dev/null
  psql_srv "$n" "alter system set ssl=on" >/dev/null
  psql_srv "$n" "alter system set ssl_cert_file='/var/lib/postgresql/certs/server.crt'" >/dev/null
  psql_srv "$n" "alter system set ssl_key_file='/var/lib/postgresql/certs/server.key'" >/dev/null
  psql_srv "$n" "alter system set client_connection_check_interval = 1000" >/dev/null
  psql_srv "$n" "alter system set pg_connect.drain_timeout_ms = 3000" >/dev/null
  psql_srv "$n" "alter user postgres password 'live'" >/dev/null
}

# pg_up name keyname backend_ip   -- PostgreSQL + pg_connect supervising the helper; the extension is
# configured from the binding status of $PFX-<keyname> (authority, vpc) and its own key. No overrides.
pg_up() {
  local n=$1 k=$2 bip=$3 c; c=$(pgname "$n")
  load_binding "$k"
  pg_box "$n"
  podman cp "$SEC/$k.key" "$c:/var/lib/postgresql/pgc/key"
  podman exec -u root "$c" sh -c 'chown postgres:postgres /var/lib/postgresql/pgc/key && chmod 600 /var/lib/postgresql/pgc/key'
  set_policy "$n" "$B_NET $bip" noreload
  for kv in "enabled=on" "helper_path='/usr/local/lib/pg-connect/pg-connect-helper'" "authority='$B_AUTH'" \
    "vpc='$B_VPC'" "key_file='/var/lib/postgresql/pgc/key'" "policy_file='/var/lib/postgresql/pgc/policy'"; do
    psql_srv "$n" "alter system set pg_connect.$kv" >/dev/null
  done
  podman restart -t 20 "$c" >/dev/null; wait_pg "$n"
  psql_srv "$n" "create extension if not exists pg_connect" >/dev/null   # the SQL functions must exist before pg_connect_ready()
  wait_ready "$n" "${READY_TIMEOUT:-180}" >/dev/null && wait_up "$n"
}

# pg_up_sql name  -- PostgreSQL with only shared_preload_libraries set; the setup is left to SQL.
pg_up_sql() {
  pg_box "$1" sql
  podman restart -t 20 "$(pgname "$1")" >/dev/null; wait_pg "$1"
  psql_srv "$1" "create extension pg_connect" >/dev/null
}
pg_restart() { # name -> seconds until pg_connect_ready()
  local c; c=$(pgname "$1")
  # Called in || or $( ) contexts, where set -e doesn't apply: stop at the first failure.
  podman restart -t 20 "$c" >/dev/null || return 1
  wait_pg "$1" || return 1
  wait_ready "$1" "${2:-180}"
}
# pg_connect_ready() turns true up to a second before a statistics sample says so: wait for that sample.
wait_up() { for i in $(seq 100); do [ "$(pstat "$1" "state in ('up', 'fallback')" 2>/dev/null)" = t ] && return 0; sleep 0.1; done; return 1; }
pg_reload() { # name [timeout_s]: apply settings that need a new helper -> seconds until that helper is ready
  local g t0; g=$(pstat "$1" generation); t0=$(now)
  psql_srv "$1" "select pg_reload_conf()" >/dev/null
  while :; do
    [ "$(psql_srv "$1" "select pg_connect_ready() and generation > ${g:-0} from pg_connect_stats()")" = t ] && break
    [ "$(python3 -I -c "import sys;print(float(sys.argv[1])-float(sys.argv[2])>float(sys.argv[3]))" "$(now)" "$t0" "${2:-180}")" = True ] && return 1
    sleep 0.2
  done
  since "$t0"; wait_up "$1"
}
set_policy() { # name "lines" [noreload]
  local c; c=$(pgname "$1"); printf '%s\n' "$2" > "$W/policy-$1"
  podman cp "$W/policy-$1" "$c:/var/lib/postgresql/pgc/policy"
  podman exec -u root "$c" sh -c 'chown postgres:postgres /var/lib/postgresql/pgc/policy && chmod 644 /var/lib/postgresql/pgc/policy'
  [ "${3:-}" = noreload ] || { psql_srv "$1" "select pg_reload_conf()" >/dev/null; sleep 2; }
}
helper_pid() { podman exec "$(pgname "$1")" sh -c "pgrep -f 'pg-connect-helper' | head -1" 2>/dev/null; }

# cli_up name [extra connectd flags]   -- connectd tunnel as root in a container, from the binding status
cli_up() {
  local n=$1; shift; local c; c=$(cliname "$n")
  load_binding "$n"
  podman rm -f -t 3 "$c" >/dev/null 2>&1 || true
  "${RUN[@]}" --name "$c" --cap-add NET_ADMIN --device /dev/net/tun -v "$CONNECTD:/connectd:ro" -v "$SEC:/sec:ro" -v "$W:/ca:ro" \
    --entrypoint /connectd "$IMG" tunnel -key-file "/sec/$n.key" -authority "$B_AUTH" -vpc "$B_VPC" \
    -allow-address "$B_PFX96" -allow-route "$B_ROUTES" "$@" >/dev/null
  # connectd has no keepalive: an idle tunnel dies after ~39 s ("tunnel read: timeout: no recent network activity")
  # and the reconnect then meets 503 for ~38 s (previous session still held). Keep it busy unless NOKA=1.
  [ "${NOKA:-0}" = 1 ] || podman exec -d "$c" python3 -I -c '
import socket, time
s = socket.socket(socket.AF_INET6, socket.SOCK_DGRAM)
while True:
    try: s.sendto(b"x", ("fd53::53", 53))
    except OSError: pass
    time.sleep(8)' >/dev/null 2>&1 || true
}
cli_data() { # name addr db [timeout_s] -> seconds until a query through the tunnel succeeds; rc 1 on timeout
  local t0; t0=$(now)
  until CT=4 cpsql "$1" "$2" "select 1" "$3" >/dev/null 2>&1; do
    [ "$(python3 -I -c "import sys;print(float(sys.argv[1])-float(sys.argv[2])>float(sys.argv[3]))" "$(now)" "$t0" "${4:-120}")" = True ] && return 1
    sleep 0.5
  done
  since "$t0"
}
cli_wait() { # name [timeout_s] -> seconds until "attached" on stdout; rc 1 if the container exited/timeout
  local c t0; c=$(cliname "$1"); t0=$(now)
  while ! podman logs "$c" 2>&1 | grep -q 'msg=attached'; do
    [ "$(podman inspect -f '{{.State.Running}}' "$c" 2>/dev/null)" = true ] || return 1
    [ "$(python3 -I -c "import sys;print(float(sys.argv[1])-float(sys.argv[2])>float(sys.argv[3]))" "$(now)" "$t0" "${2:-120}")" = True ] && return 1
    sleep 0.2
  done
  since "$t0"
}
cli_addr() { podman logs "$(cliname "$1")" 2>&1 | sed -n 's/.*msg=attached .*address=\([0-9a-f:]*\).*/\1/p' | tail -1; }
cpsql() { # cli name, server addr, query [dbname]  -> output, from the client container through the tunnel
  podman exec -e PGPASSWORD=live -e PGCONNECT_TIMEOUT=${CT:-15} "$(cliname "$1")" psql -X -qAt -v ON_ERROR_STOP=1 \
    "host=db.live hostaddr=$2 port=5432 user=postgres dbname=postgres sslmode=verify-full sslrootcert=/ca/${4:-db1}-ca.crt channel_binding=require" -c "$3"
}
down_all() { podman ps -a --format '{{.Names}}' | grep "^$PFX-" | xargs -r podman rm -f -t 3 >/dev/null 2>&1 || true; }

# bind_latency name -> seconds from creationTimestamp to the Ready condition's lastTransitionTime (server clock)
bind_latency() {
  dc get connectnetworkbindings.connect.datumapis.com "$PFX-$1" -o json | python3 -I -c '
import json, sys, datetime as d
o = json.load(sys.stdin); f = lambda x: d.datetime.strptime(x, "%Y-%m-%dT%H:%M:%SZ")
c = [c for c in o["status"]["conditions"] if c["type"] == "Ready" and c["status"] == "True"]
print((f(c[0]["lastTransitionTime"]) - f(o["metadata"]["creationTimestamp"])).total_seconds() if c else "n/a")'
}

wait_gone() { # kind name [timeout_s] -> seconds until the object is gone
  local t0; t0=$(now)
  while dc get "$1" "$2" >/dev/null 2>&1; do
    [ "$(python3 -I -c "import sys;print(float(sys.argv[1])-float(sys.argv[2])>float(sys.argv[3]))" "$(now)" "$t0" "${3:-120}")" = True ] && return 1; sleep 2
  done; since "$t0"
}

# cli_attach_secs name -> seconds from the container's StartedAt to the first 'tunnel up' log line, both from the
# container itself (podman inspect + connectd's own log timestamps); empty if never attached.
cli_attach_secs() {
  local c; c=$(cliname "$1")
  python3 -I - "$(podman inspect -f '{{.State.StartedAt}}' "$c")" "$(podman logs "$c" 2>&1 | grep -m1 'msg="tunnel up"' | sed 's/^time=\([^ ]*\) .*/\1/')" <<'PY'
import sys, re, datetime as d
def p(s):
    s = re.sub(r"(\.\d{6})\d+", r"\1", s.split(" m=")[0].replace(" +0000 UTC", "+00:00").replace("Z", "+00:00"))
    return d.datetime.fromisoformat(s.replace(" ", "T", 1) if " " in s else s)
a, b = sys.argv[1:3]
print(round((p(b) - p(a)).total_seconds(), 2) if b else "")
PY
}
