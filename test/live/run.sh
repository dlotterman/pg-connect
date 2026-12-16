#!/bin/bash
# Live evaluation against Datum Connect's self-serve MASQUE path (key-based; no grants, no overrides).
#   A  control plane: Connector + ConnectGateway + ConnectNetworkBinding for a server and a client, status read
#   C  server: PostgreSQL + pg_connect supervising pg-connect-helper, configured from the binding status
#      (pg_connect.key_file / authority / vpc; system CA roots, no SNI or CA override)
#   D  client: `connectd tunnel` with its own key + psql verify-full + SCRAM through the tunnel
#   E  admission: policy narrowed to the client's /96, then to another prefix (refused)
#   F  transports: the server forced to h3, then h2; the same psql checks on each
#   G  payload: 8 MiB COPY each way, timings only
#   S  no secrets (keys, tokens) in any log
# Objects are named pgc-live-<name> with label app=pgc-live. KEEP=1 keeps the Connectors/bindings;
# the gateway $GATEWAY (pgc-live) is created if missing and is never deleted by this script.
# Env: STAGES (default ACDEFGS)  KEEP  PROJECT  GATEWAY  HTTP_PROXY is NOT used in containers.
# Prereqs: helper/scripts/build.sh; image localhost/pgc-sup-pg18:oauth; connectd built into
#   test/live/work/connectd from github.com/datum-cloud/connect connect-daemon (cmd/connectd), e.g.
#   podman run --rm -e GOTOOLCHAIN=local -e GOMODCACHE=/cache/gomod -v SRC/connect-daemon:/src:ro \
#     -v helper/.cache:/cache -v test/live/work:/out -w /src golang:1.27-bookworm go build -trimpath -o /out/connectd ./cmd/connectd
# Output: test/live/work/live.out
set -euo pipefail
. "$(dirname "$0")/lib.sh"
exec > >(tee "$W/live.out") 2>&1
STAGES=${STAGES:-ACDEFGS}
on() { [[ $STAGES == *$1* ]]; }
trap 'down_all; [ "${KEEP:-0}" = 1 ] || cleanup_objs' EXIT
cleanup_objs() { for n in db1 cli1; do rm_binding $n >/dev/null 2>&1 || true; rm_connector $n >/dev/null 2>&1 || true; done; }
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

if on C; then
  echo; echo "== C. server: PostgreSQL + pg_connect + pg-connect-helper (own key; authority/vpc from the binding)"
  t0=$(now); pg_up db1 db1 $SIP; echo "  setup + first ready: $(since "$t0") s"
  check "server tunnel up with a gVPC address" '[ "$(pstat db1 "state in ('"'"'up'"'"','"'"'fallback'"'"') and address is not null")" = t ]'
  SADDR=$(pstat db1 "host(address)"); echo "  server address: $SADDR  transport=$(pstat db1 transport)"
  podman logs "$(pgname db1)" 2>&1 | grep -E 'pg-connect-helper|lifecycle event=' | tail -6 | sed 's/^/  log: /'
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
  check "server counts the session" '[ "$(pstat db1 "sessions_accepted >= 1")" = t ]'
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
    t=$(pg_restart db1) || t=timeout; echo "  $h: ready after $t s"
    check "server up over $h" '[ "$(pstat db1 transport)" = '"$h"' ]'
    SADDR=$(pstat db1 "host(address)")
    check "psql over server $h" '[ "$(cpsql cli1 $SADDR "select inet_client_addr()" db1)" = $SIP ]'
  done
  psql_srv db1 "alter system set pg_connect.http = 'auto'" >/dev/null; pg_restart db1 >/dev/null
  SADDR=$(pstat db1 "host(address)")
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

if on S; then
  echo; echo "== S. secrets"
  all=$(podman logs "$(pgname db1)" 2>&1; podman logs "$(cliname cli1)" 2>&1) || true
  for k in db1 cli1; do
    check "$k private key absent from logs" '! grep -qF "$(cat "$SEC/$k.key")" <<<"$all"'
  done
  check "no dck1 token in logs" '! grep -q "dck1\." <<<"$all"'
fi
echo; [ $fails = 0 ] && echo "ALL LIVE CHECKS PASSED" || { echo "$fails CHECK(S) FAILED"; exit 1; }
