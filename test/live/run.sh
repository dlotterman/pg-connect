#!/bin/bash
# Live evaluation against Datum Connect's self-serve MASQUE path (key-based; no grants, no overrides).
#   A  control plane: Connector + ConnectGateway + ConnectNetworkBinding for a server and a client, status read
#   T  tokens: does the gateway accept a Connector key token twice? (pgc-harness tokenreuse with db1's key,
#      before db1's server starts; a session on that key would replace the server's)
#   C  server: PostgreSQL + pg_connect supervising pg-connect-helper, configured from the binding status
#      (pg_connect.key_file / authority / vpc; system CA roots, no SNI or CA override)
#   D  client: `connectd tunnel` with its own key + psql verify-full + SCRAM through the tunnel
#   E  admission: policy narrowed to the client's /96, then to another prefix (refused)
#   F  transports: the server forced to h3, then h2, by reload; the same psql checks on each
#   R  reload: limits under an open session, refused and malformed settings, recovery; PostgreSQL never restarts
#   G  payload: 8 MiB COPY each way, timings only
#   Q  SQL setup: a second server set up only with the pg_connect functions; its key never leaves PostgreSQL.
#      a delegated role registers with pg_connect_registration() + datumctl apply and pg_connect_configure_from();
#      the TLS check; autostart after a restart; key rotation with register --public-key
#   S  no secrets (keys, tokens) in any log
# Objects are named pgc-live-<name> with label app=pgc-live. KEEP=1 keeps the Connectors/bindings;
# the gateway $GATEWAY (pgc-live) is created if missing and is never deleted by this script.
# Env: STAGES (default ATCDEFRGQS)  KEEP  PROJECT  GATEWAY  DATUMCTL  REGWRAP (a command that runs
#   pg-connect-helper register with the network settings the Datum API needs; empty: none).
#   HTTP_PROXY is NOT used in containers.
# Prereqs: helper/scripts/build.sh; image localhost/pgc-sup-pg18:oauth; connectd built into
#   test/live/work/connectd from github.com/datum-cloud/connect connect-daemon (cmd/connectd), e.g.
#   podman run --rm -e GOTOOLCHAIN=local -e GOMODCACHE=/cache/gomod -v SRC/connect-daemon:/src:ro \
#     -v helper/.cache:/cache -v test/live/work:/out -w /src golang:1.27-bookworm go build -trimpath -o /out/connectd ./cmd/connectd
# Output: test/live/work/live.out
set -euo pipefail
. "$(dirname "$0")/lib.sh"
exec > >(tee "$W/live.out") 2>&1
STAGES=${STAGES:-ATCDEFRGQS}
on() { [[ $STAGES == *$1* ]]; }
trap 'down_all; [ "${KEEP:-0}" = 1 ] || cleanup_objs' EXIT
cleanup_objs() { for n in db1 cli1 db2; do rm_binding $n >/dev/null 2>&1 || true; rm_connector $n >/dev/null 2>&1 || true; done; }
[ -x "$CONNECTD" ] || { echo "missing $CONNECTD (see header)"; exit 2; }
SIP=127.0.1.17

if on A; then
  echo "== A. control plane  $(date -u +%FT%TZ)  project=$PROJECT gateway=$GATEWAY"
  check "key files are 0600" '[ "$(stat -c %a "$SEC/db1.key" 2>/dev/null || echo 0)" = 600 ] || gen_key db1; gen_key cli1; [ "$(stat -c %a "$SEC/db1.key")" = 600 ] && [ "$(stat -c %a "$SEC/cli1.key")" = 600 ]'
  dc get connectgateways.connect.datumapis.com "$GATEWAY" >/dev/null 2>&1 || { echo "  creating gateway"; mk_gateway; }
  t=$(wait_cond connectgateways.connect.datumapis.com "$GATEWAY" Ready 900) && echo "  gateway Ready (waited $t s)"
  for n in db1 cli1; do mk_connector $n >/dev/null; mk_binding $n >/dev/null; done
  for n in db1 cli1; do
    t=$(wait_binding $n 900) || t=timeout
    check "binding $PFX-$n Ready ($t s)" '[ "$t" != timeout ]'
    load_binding $n; echo "  $n: authority=$B_AUTH vpc=$B_VPC address=$B_ADDR prefix=$B_PFX96 routes=$B_ROUTES location=$B_LOC mtu=$B_MTU"
  done
fi

if on T; then
  echo; echo "== T. tokens: a Connector key token sent twice (db1's key, before its server starts)"
  load_binding db1
  rc=0
  out=$(podman run --rm --http-proxy=false --entrypoint /bin-h/pgc-harness -v "$SYSCA:/etc/ssl/certs/ca-certificates.crt:ro" \
    -v "$ROOT/helper/bin:/bin-h:ro" -v "$SEC:/sec:ro" "$IMG" \
    tokenreuse --authority "$B_AUTH" --vpc "$B_VPC" --key-file /sec/db1.key --http h2 2>&1) || rc=$?
  echo "$out" | sed 's/^/  /'
  check "a new token is admitted, before and after the repeat" '[ $rc = 0 ]'
  check "the probe printed no token" '! grep -q "dck1\." <<<"$out"'
  echo "  INFO $(grep '^verdict' <<<"$out" || echo 'verdict: none')"
fi
if on C; then
  echo; echo "== C. server: PostgreSQL + pg_connect + pg-connect-helper (own key; authority/vpc from the binding)"
  t0=$(now); pg_up db1 db1 $SIP; echo "  setup + first ready: $(since "$t0") s"
  check "server tunnel up with a gVPC address" '[ "$(pstat db1 "state in ('"'"'up'"'"','"'"'fallback'"'"') and address is not null")" = t ]'
  SADDR=$(pstat db1 "host(address)"); echo "  server address: $SADDR  transport=$(pstat db1 transport)"
  podman logs "$(pgname db1)" 2>&1 | grep -E 'pg-connect-helper|lifecycle event=' | tail -6 | sed 's/^/  log: /'
  t=$(wait_resources db1) || t=timeout
  check "server helper confined (seccomp, landlock-fs, no-new-privs)" \
    '[ "$(psql_srv db1 "select sandbox @> array['"'"'seccomp'"'"','"'"'landlock-fs'"'"','"'"'no-new-privs'"'"'] from pg_connect_resources()")" = t ]'
  echo "  resources: $(psql_srv db1 "select format('sandbox=%s landlock_abi=%s memory=%s/%s MiB files=%s/%s threads=%s', sandbox, landlock_abi, memory_bytes>>20, memory_limit_bytes>>20, open_files, open_files_limit, threads) from pg_connect_resources()")"
  # Connect's own view of the device: the binding's Connected condition and session.
  t0=$(now); st=
  while [ "$(since "$t0" | cut -d. -f1)" -lt "${STATUS_WAIT:-60}" ]; do
    st=$(reg status --name $PFX-db1 2>&1) && grep -q '^gateway: *connected over' <<<"$st" && break; sleep 5
  done
  sed 's/^/  status: /' <<<"$st"
  # Informational: on 2026-12-24 the service said NoSession for 5 min with the tunnel up.
  echo "  INFO the gateway counts the server as connected: $(grep -q '^gateway: *connected over h[23]' <<<"$st" && echo yes || echo no)"
  check "pg-connect-helper status: the address the server uses" 'grep -q "^address: *$SADDR\$" <<<"$st"'
fi

if on D; then
  echo; echo "== D. client: connectd tunnel (own key) + psql over the gVPC"
  cli_up cli1; t=$(cli_wait cli1) || t=fail; echo "  tunnel attached after $t s"
  CADDR=$(cli_addr cli1); echo "  client address: $CADDR"
  podman logs "$(cliname cli1)" 2>&1 | grep -E 'attached|stopped|refused|error' | tail -3 | sed 's/^/  cli: /'
  check "client tunnel up" '[ -n "$CADDR" ]'
  t0=$(now)
  check "psql (verify-full, SCRAM, channel_binding=require) reaches the server as $SIP" '[ "$(cpsql cli1 $SADDR "select inet_client_addr()" db1)" = $SIP ]'
  echo "  first connect+query: $(since "$t0") s"
  sleep 1.5; check "server counts the session" '[ "$(pstat db1 "sessions_accepted >= 1")" = t ]'
  for i in 1 2 3 4 5; do t0=$(now); cpsql cli1 $SADDR 'select 1' db1 >/dev/null; echo "  connect+query $(since "$t0") s"; done
fi

if on E && [ -n "${CADDR:-}" ]; then
  echo; echo "== E. admission against the real gateway"
  set_policy db1 "$B_PFX96 $SIP"   # note: B_PFX96 is cli1's /96 only if load_binding last ran for cli1
  check "policy narrowed to the client's /96: still allowed" '[ "$(cpsql cli1 $SADDR "select 1" db1)" = 1 ]'
  r0=$(pstat db1 refused_no_policy)
  set_policy db1 "2001:db8::/64 $SIP"   # documentation prefix: matches no peer
  check "policy without the client's prefix: refused" '! cpsql cli1 $SADDR "select 1" db1 2>/dev/null'
  sleep 1.5; check "refusal counted (refused_no_policy)" '[ "$(pstat db1 refused_no_policy)" -gt "$r0" ]'
  set_policy db1 "$B_NET $SIP"
fi

if on F && [ -n "${CADDR:-}" ]; then
  echo; echo "== F. transports (server forced; client stays on auto)"
  for h in h3 h2; do
    psql_srv db1 "alter system set pg_connect.http = '$h'" >/dev/null
    t=$(pg_reload db1) || t=timeout; echo "  $h: new helper ready $t s after the reload"
    check "server up over $h" '[ "$(pstat db1 transport)" = '"$h"' ]'
    SADDR=$(pstat db1 "host(address)")
    check "psql over server $h" '[ "$(cpsql cli1 $SADDR "select inet_client_addr()" db1)" = $SIP ]'
  done
  psql_srv db1 "alter system set pg_connect.http = 'auto'" >/dev/null; echo "  auto: new helper ready $(pg_reload db1 || echo timeout) s after the reload"
  SADDR=$(pstat db1 "host(address)")
fi

if on R && [ -n "${CADDR:-}" ]; then
  echo; echo "== R. setting changes by pg_reload_conf()"
  sets() { psql_srv db1 "alter system set pg_connect.$1" >/dev/null; }
  gen() { pstat db1 generation; }
  loglines() { podman logs "$(pgname db1)" 2>&1 | grep -c -- "$1"; }
  sleepers() { psql_srv db1 "select count(*) from pg_stat_activity where query = 'select pg_sleep(90)'"; }
  pm0=$(psql_srv db1 "select pg_postmaster_start_time()"); g0=$(gen)
  podman exec "$(pgname db1)" sh -c 'tr "\0" " " < /proc/$(pgrep -f pgc-supervised | head -1)/cmdline' | sed 's/^/  helper command line: /'; echo
  check "no key path, gateway or gVPC on the helper command line" '! podman exec "$(pgname db1)" sh -c "tr \"\\0\" \" \" < /proc/\$(pgrep -f pgc-supervised | head -1)/cmdline" | grep -qE "key|gateway|datum|$B_VPC"'

  podman exec -d -e PGPASSWORD=live "$(cliname cli1)" psql -X -q "host=db.live hostaddr=$SADDR user=postgres dbname=postgres sslmode=verify-full sslrootcert=/ca/db1-ca.crt" -c "select pg_sleep(90)"
  for i in $(seq 100); do [ "$(sleepers)" = 1 ] && break; sleep 0.2; done
  sets "max_connections = 1"; psql_srv db1 "select pg_reload_conf()" >/dev/null; sleep 2
  check "limit lowered to 1 under an open session: it survives, same helper" '[ "$(sleepers)" = 1 ] && [ "$(gen)" = "$g0" ]'
  check "a second session is refused" '! CT=6 cpsql cli1 $SADDR "select 1" db1 2>/dev/null'
  sets "max_connections = 64"; psql_srv db1 "select pg_reload_conf()" >/dev/null; sleep 2
  check "limit raised: a second session is admitted" '[ "$(cpsql cli1 $SADDR "select 1" db1)" = 1 ]'

  printf 'not a policy\n' > "$W/bad"; podman cp "$W/bad" "$(pgname db1):/var/lib/postgresql/pgc/bad-policy"
  podman exec -u root "$(pgname db1)" sh -c 'cd /var/lib/postgresql/pgc; cp bad-policy bad-key; chown postgres:postgres bad-*; chmod 600 bad-*'
  sets "policy_file = '/var/lib/postgresql/pgc/bad-policy'"; sets "drain_timeout_ms = 1000"
  psql_srv db1 "select pg_reload_conf()" >/dev/null; sleep 2
  check "malformed policy: rejected, the session and the helper stay" '[ "$(sleepers)" = 1 ] && [ "$(gen)" = "$g0" ] && [ "$(loglines "policy reload failed")" -ge 1 ]'
  sets "policy_file = '/var/lib/postgresql/pgc/policy'"
  sets "key_file = '/var/lib/postgresql/pgc/missing'"; psql_srv db1 "select pg_reload_conf()" >/dev/null; sleep 1
  check "missing key file: reload refused, the session and the helper stay" '[ "$(sleepers)" = 1 ] && [ "$(gen)" = "$g0" ] && [ "$(loglines "event=reload_refused")" -ge 1 ]'

  sets "key_file = '/var/lib/postgresql/pgc/bad-key'"; psql_srv db1 "select pg_reload_conf()" >/dev/null; sleep 8
  check "malformed key: the old helper is gone and the new one exits with code 2" '! ready db1 && [ "$(loglines "exit_code=2")" -ge 1 ]'
  sets "key_file = '/var/lib/postgresql/pgc/key'"; tk=$(now); psql_srv db1 "select pg_reload_conf()" >/dev/null
  t=$(wait_ready db1 180) || t=timeout; echo "  key corrected: ready again $t s after the reload"
  check "the corrected key brings the tunnel back" '[ "$t" != timeout ]'
  wait_up db1; SADDR=$(pstat db1 "host(address)")
  echo "  first psql through the tunnel $(cli_data cli1 $SADDR db1 120 || echo TIMEOUT) s later"
  check "psql works again" '[ "$(cpsql cli1 $SADDR "select 1" db1)" = 1 ]'
  check "PostgreSQL never restarted" '[ "$(psql_srv db1 "select pg_postmaster_start_time()")" = "$pm0" ]'
  podman logs "$(pgname db1)" 2>&1 | grep -E 'reload_|helper_exit|helper_stopping|retry in|exit 2|503|policy reload' | tail -25 | cut -c1-230 | sed 's/^/  log: /'
fi

if on G && [ -n "${CADDR:-}" ]; then
  echo; echo "== G. payload: 8 MiB each way (server transport $(pstat db1 transport))"
  t0=$(now)
  check "8 MiB server->client" '[ "$(cpsql cli1 $SADDR "copy (select repeat(md5(i::text),32) from generate_series(1,8192) i) to stdout" db1 | wc -c)" -gt 8000000 ]'
  echo "  down: $(since "$t0") s"
  psql_srv db1 "create table if not exists live_sink(t text)" >/dev/null
  t0=$(now)
  check "8 MiB client->server" 'podman exec -e PGPASSWORD=live "$(cliname cli1)" sh -c "head -c 6291456 /dev/urandom | base64 -w 1024 | psql -X -q \"host=db.live hostaddr=$SADDR user=postgres dbname=postgres sslmode=verify-full sslrootcert=/ca/db1-ca.crt\" -c \"copy live_sink from stdin\""'
  echo "  up: $(since "$t0") s"
  psql_srv db1 "select pg_size_pretty(sum(length(t))) from live_sink" | sed 's/^/  stored: /'
  pstat db1 "state||' '||transport||' reconnects='||reconnects||' dropped='||tunnel_packets_dropped||' accepted='||sessions_accepted" | sed 's/^/  stats: /'
fi

if on Q && [ -n "${CADDR:-}" ]; then
  echo; echo "== Q. SQL setup: preload only, then the pg_connect functions"
  pg_up_sql db2
  st2() { psql_srv db2 "select concat_ws('/', mode, state) from pg_connect_status()"; }
  check "status before setup: sql/not_configured" '[ "$(st2)" = sql/not_configured ]'
  # A role that isn't a superuser does the setup, with EXECUTE on the functions (docs/research/sql-admin.md).
  psql_srv db2 "create role pgc_admin login; grant execute on function pg_connect_public_key(), pg_connect_registration(text, text, text, text, text), pg_connect_configure(text, text, boolean), pg_connect_configure_from(jsonb), pg_connect_allow(cidr, inet), pg_connect_start(), pg_connect_status() to pgc_admin" >/dev/null
  psql_adm() { podman exec -i "$(pgname db2)" psql -X -qAt -U pgc_admin -d postgres -v ON_ERROR_STOP=1 "$@"; }
  pub2=$(psql_adm -c "select pg_connect_public_key()")
  check "the helper next to postgres made a key" '[[ "$pub2" =~ ^[0-9a-f]{64}$ ]]'
  t0=$(now)
  check "pg_connect_registration() prints objects that datumctl applies" 'psql_adm -c "select pg_connect_registration('"'"'$PFX-db2'"'"', '"'"'$GATEWAY'"'"')" > "$W/q-objects.yaml" && grep -q "\"publicKey\": \"$pub2\"" "$W/q-objects.yaml" && dc apply -f - < "$W/q-objects.yaml" > "$W/q-apply.out" 2>&1'
  t=$(wait_binding db2 900) || t=timeout
  echo "  binding Ready $t s after apply ($(since "$t0") s in all)"
  dc get connectnetworkbindings.connect.datumapis.com "$PFX-db2" -o json > "$W/q-binding.json" 2>/dev/null || true
  addr2=$(psql_adm -v "b=$(cat "$W/q-binding.json")" <<<"select pg_connect_configure_from(:'b')" 2>"$W/q-configure.err") || addr2=
  echo "  device address $addr2"
  check "pg_connect_configure_from() takes the Ready binding" '[ "$t" != timeout ] && [ -n "$addr2" ] && [ "$(st2)" != sql/not_configured ]'
  denied() { ! psql_adm -c "$1" > /dev/null 2> "$W/q-denied.err" && grep -q "$2" "$W/q-denied.err"; }
  check "the delegated role can't choose a source" 'denied "select pg_connect_allow('"'"'fd00::/64'"'"', '"'"'127.0.1.99'"'"')" "only a superuser can choose the source address"'
  check "the delegated role can't turn off the TLS check" 'denied "select pg_connect_configure(require_tls => false)" "only a superuser can turn off the TLS check"'
  load_binding db2
  check "pg_connect_allow() gives the gVPC network 127.0.1.17" '[ "$(psql_adm -c "select pg_connect_allow('"'"'$B_NET'"'"')")" = 127.0.1.17 ]'
  t0=$(now); psql_adm -c "select pg_connect_start()" >/dev/null
  t=$(wait_ready db2 180) || t=timeout; echo "  ready $t s after pg_connect_start()"
  check "the tunnel starts with the key from SQL" '[ "$t" != timeout ] && wait_up db2'
  check "status: sql/ready" '[ "$(st2)" = sql/ready ]'
  S2=$(pstat db2 "host(address)"); echo "  server address: $S2  transport=$(pstat db2 transport)"
  check "pg_connect_configure_from() returned the tunnel's address" '[ -n "$addr2" ] && [ "$(pstat db2 "host(address)::inet = host('"'"'$addr2'"'"'::inet)::inet")" = t ]'
  echo "  first psql through the tunnel $(cli_data cli1 "$S2" db2 120 || echo TIMEOUT) s after ready"
  check "psql reaches the SQL-configured server as 127.0.1.17" '[ "$(cpsql cli1 "$S2" "select inet_client_addr()" db2)" = 127.0.1.17 ]'
  nossl() { podman exec -e PGPASSWORD=live -e PGCONNECT_TIMEOUT=10 "$(cliname cli1)" psql -X -qAt \
    "host=$S2 port=5432 user=postgres dbname=postgres sslmode=$1" -c "select 1" 2>&1; }
  out=$(nossl disable || true); echo "  sslmode=disable: $(tr '\n' ' ' <<<"$out" | cut -c1-240)"
  check "sslmode=disable: refused by the TLS check" 'grep -q "pg-connect accepts only encrypted connections" <<<"$out"'
  check "sslmode=prefer: admitted with TLS" '[ "$(nossl prefer)" = 1 ]'
  g2=$(pstat db2 generation)
  psql_srv db2 "select pg_connect_deny('$B_NET')" >/dev/null; sleep 1
  check "pg_connect_deny(): refused, same helper" '! CT=6 cpsql cli1 "$S2" "select 1" db2 2>/dev/null && [ "$(pstat db2 generation)" = "$g2" ]'
  src2=$(psql_srv db2 "select pg_connect_allow('$B_NET')"); sleep 1
  check "pg_connect_allow() again: a new address ($src2), never 127.0.1.17 again" '[ "$src2" = 127.0.1.18 ]'
  check "pg_connect_allow() again: admitted from it, same helper" '[ "$(cpsql cli1 "$S2" "select inet_client_addr()" db2)" = "$src2" ] && [ "$(pstat db2 generation)" = "$g2" ]'
  check "the server tunnel stayed up" '[ "$(pstat db2 "state in ('"'"'up'"'"','"'"'fallback'"'"')")" = t ]'

  pm1=$(psql_srv db2 "select pg_postmaster_start_time()")
  t=$(pg_restart db2) || t=timeout; echo "  restart: ready $t s after the server came back"
  pm2=$(psql_srv db2 "select pg_postmaster_start_time()" 2>/dev/null || true)
  check "the server restarted (new postmaster start time)" '[ -n "$pm2" ] && [ "$pm2" != "$pm1" ]'
  check "autostart: the tunnel starts again after a restart, without pg_connect_start()" '[ "$t" != timeout ] && [ "$(st2)" = sql/ready ]'
  wait_up db2; S2=$(pstat db2 "host(address)")
  echo "  first psql after the restart $(cli_data cli1 "$S2" db2 120 || echo TIMEOUT) s after ready"

  echo "  key rotation against Datum Connect (same device name)"
  seed_old=$(psql_srv db2 "select private_key from pgconnect.settings" 2>/dev/null || true)
  check "read the current SQL key (for stage S)" '[[ "$seed_old" =~ ^[0-9a-f]{64}$ ]]'
  pub3=$(psql_srv db2 "select pg_connect_rotate_key()")
  check "pg_connect_rotate_key() returns a new key; the tunnel keeps the old one" '[[ "$pub3" =~ ^[0-9a-f]{64}$ ]] && [ "$pub3" != "$pub2" ] && [ "$(psql_srv db2 "select pg_connect_public_key()")" = "$pub2" ] && [ "$(cpsql cli1 "$S2" "select 1" db2)" = 1 ]'
  # A probe every second through the client measures the outage: the last success before it and the first after.
  # It reads the address from /tmp/probe.addr, which is updated if the rotation changes it.
  podman exec "$(cliname cli1)" sh -c "rm -f /tmp/probe.log /tmp/probe.stop; echo $S2 > /tmp/probe.addr"
  podman exec -d -e PGPASSWORD=live "$(cliname cli1)" sh -c 'while [ ! -e /tmp/probe.stop ]; do
    A=$(cat /tmp/probe.addr)
    if PGCONNECT_TIMEOUT=2 psql -X -qAt "host=db.live hostaddr=$A port=5432 user=postgres dbname=postgres sslmode=verify-full sslrootcert=/ca/db2-ca.crt" -c "select 1" >/dev/null 2>&1
    then echo "$(date +%s.%N) ok"; else echo "$(date +%s.%N) fail"; fi >> /tmp/probe.log; sleep 1; done' >/dev/null
  sleep 3
  # Each step needs the one before it: stop at the first failure, so the server never switches to an
  # unregistered key or applies an empty statement.
  rot=ok; tr0=$(now)
  reg unregister --name $PFX-db2 > "$W/q-unregister.out" 2>&1 || rot=unregister
  check "unregister the old device" '[ $rot = ok ]'
  if [ $rot = ok ]; then
    reg register --name $PFX-db2 --gateway $GATEWAY --public-key "$pub3" --timeout 15m > "$W/q-rotate.sql" 2> "$W/q-rotate.err" || rot=register
    grep -q "^SELECT pg_connect_configure(" "$W/q-rotate.sql" 2>/dev/null || rot=register
    check "register the new key under the same name, and it prints the statement" '[ $rot = ok ]'
  fi
  if [ $rot = ok ]; then
    echo "  re-registered $(since "$tr0") s after unregister; $(grep -o 'Ready: address [^,]*' "$W/q-rotate.err" | tail -1)"
    g3=$(pstat db2 generation)
    check "switch key and gateway in one transaction" '{ echo "BEGIN;"; echo "SELECT pg_connect_rotate_key(true);"; cat "$W/q-rotate.sql"; echo "COMMIT;"; } | podman exec -i "$(pgname db2)" psql -X -q -U postgres -v ON_ERROR_STOP=1 >/dev/null && [ "$(psql_srv db2 "select pg_connect_public_key()")" = "$pub3" ]'
    t=$(wait_ready db2 300) || t=timeout
    check "the tunnel comes back with the new key" '[ "$t" != timeout ] && wait_up db2 && [ "$(pstat db2 generation)" -gt "${g3:-0}" ]'
    S3=$(pstat db2 "host(address)"); echo "  address before $S2, after $S3"
    podman exec "$(cliname cli1)" sh -c "echo $S3 > /tmp/probe.addr"
    d=$(cli_data cli1 "$S3" db2 180) || d=TIMEOUT
    echo "  first psql with the new key $d s after ready; $(since "$tr0") s after unregister started"
    out=$(cpsql cli1 "$S3" "select inet_client_addr()" db2 2>&1 || true); echo "  after the rotation: $(tr '\n' ' ' <<<"$out" | cut -c1-200)"
    check "psql works after the rotation" '[ "$out" = "$src2" ]'
    seed_new=$(psql_srv db2 "select private_key from pgconnect.settings" 2>/dev/null || true)
    check "read the new SQL key (for stage S)" '[[ "$seed_new" =~ ^[0-9a-f]{64}$ ]] && [ "$seed_new" != "$seed_old" ]'
    S2=$S3
  else
    echo "  rotation stopped: $rot failed; the server keeps its old key"
  fi
  podman exec "$(cliname cli1)" touch /tmp/probe.stop; sleep 2
  podman exec "$(cliname cli1)" cat /tmp/probe.log > "$W/q-probe.log" 2>/dev/null || true
  python3 -I - "$W/q-probe.log" "$tr0" <<'PY' | sed 's/^/  /'
import sys
rows = [l.split() for l in open(sys.argv[1]) if l.strip()]
t0 = float(sys.argv[2]); fails = [float(t) for t, s in rows if s == "fail"]
if not fails: print(f"probe: {len(rows)} probes, no failure"); sys.exit()
last_ok = max((float(t) for t, s in rows if s == "ok" and float(t) < fails[0]), default=None)
first_ok = min((float(t) for t, s in rows if s == "ok" and float(t) > fails[-1]), default=None)
gap = f"{first_ok - last_ok:.1f} s" if last_ok and first_ok else "not closed"
print(f"probe: {len(rows)} probes, {len(fails)} failed; outage {gap}"
      + (f", starting {last_ok - t0:.1f} s after unregister started" if last_ok else ""))
PY
  psql_srv db2 "select pg_connect_stop()" >/dev/null; sleep 1
  check "pg_connect_stop() stops the tunnel" '[ "$(st2)" = sql/stopped ] && ! ready db2'
  podman logs "$(pgname db2)" 2>&1 | grep -E 'lifecycle event=|reads its setup|refused' | tail -12 | cut -c1-200 | sed 's/^/  log: /'
fi

if on S; then
  echo; echo "== S. secrets"
  all=$(podman logs "$(pgname db1)" 2>&1; podman logs "$(cliname cli1)" 2>&1; podman logs "$(pgname db2)" 2>&1) || true
  if on Q; then   # both SQL keys of db2, read before and after the rotation; never printed
    check "db2 SQL key before the rotation absent from logs" '[[ "${seed_old:-}" =~ ^[0-9a-f]{64}$ ]] && ! grep -qF "$seed_old" <<<"$all"'
    check "db2 SQL key after the rotation absent from logs" '[[ "${seed_new:-}" =~ ^[0-9a-f]{64}$ ]] && ! grep -qF "$seed_new" <<<"$all"'
  fi
  for k in db1 cli1; do
    check "$k private key absent from logs" '! grep -qF "$(cat "$SEC/$k.key")" <<<"$all"'
  done
  check "no dck1 token in logs" '! grep -q "dck1\." <<<"$all"'
fi
if on C; then
  echo; echo "== Z. the sandboxed helper after every stage"
  check "server helper still confined" \
    '[ "$(psql_srv db1 "select sandbox @> array['"'"'seccomp'"'"','"'"'landlock-fs'"'"','"'"'no-new-privs'"'"'] from pg_connect_resources()")" = t ]'
  echo "  resources: $(psql_srv db1 "select format('generation=%s memory=%s MiB files=%s threads=%s goroutines=%s', generation, memory_bytes>>20, open_files, threads, goroutines) from pg_connect_resources()")"
  # A call the seccomp filter refuses fails with EPERM; one it kills for ends in SIGSYS (signal 31).
  check "no helper killed by the sandbox (signal 31) or ended by a netstack error (exit 5)" \
    '! podman logs "$(pgname db1)" 2>&1 | grep -qE "event=helper_exit .*(signal=31|exit_code=5) "'
  # Exit code 2 comes from stage R's refused settings and 0 from planned stops.
  { podman logs "$(pgname db1)" 2>&1 | grep 'event=helper_exit' | grep -oE 'exit_code=[0-9]+ reason=[a-z_]+|signal=[0-9]+' | sort | uniq -c | sed 's/^/  helper exits: /'; } || true
  # A call seccomp refuses fails with EPERM, one Landlock refuses with EACCES; the helper may survive either.
  # Stage R's malformed policy also logs "policy reload failed", with a parse error: not counted here.
  denied=$(podman logs "$(pgname db1)" 2>&1 | grep '^time=' | grep -iE 'operation not permitted|permission denied' || true)
  check "no helper log line shows a refused system call or file" '[ -z "$denied" ]'
  [ -z "$denied" ] || cut -c1-200 <<<"$denied" | sort | uniq -c | head -5 | sed 's/^/  refused: /'
fi
echo; [ $fails = 0 ] && echo "ALL LIVE CHECKS PASSED" || { echo "$fails CHECK(S) FAILED"; exit 1; }
