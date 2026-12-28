#!/bin/bash
# Integration test of pg-connect-helper against the patched masquetest
# provider and postgres:18. Run `scripts/build.sh` first. Output is the
# evidence; it is also written to work/integration.out. Exit 1 if any check
# fails.
#
#   scripts/integration.sh        everything (about 4 minutes)
source "$(dirname "$0")/lib.sh"
set +e
MODE=${1:-all}
exec > >(tee "$W/integration.out") 2>&1
trap 'sup_stop; down; sleep 0.3' EXIT
rm -f "$SUPLOG"

section "setup: postgres 18 with TLS + SCRAM, harness (masquetest provider, peer netstack)"
pg_up || { echo "FAIL  postgres did not start"; exit 1; }
policy_default
# OLD_HBIN (section 9c) speaks contract 0.2; the provider accepts it too then.
harness_start ${OLD_HBIN:+--contract-versions 0.3,0.2} || { echo "FAIL  harness did not start"; exit 1; }
podman cp $PG:/var/lib/postgresql/certs/ca.crt "$W/pg-ca.crt"
TOKEN=$(sed -n 's/.*"credential":"\([^"]*\)".*/\1/p' "$W/grant.json")
echo "authority=$AUTH vpc=$VPC; helper=$HBIN"
check "grant token is non-empty" test -n "$TOKEN"

HF=(--grant-file /work/grant.json --max-connections 8 --max-connections-per-peer 2 --max-pending 4
    --setup-timeout-ms 5000 --keepalive-ms 5000)
secs() { awk -v a="$2" -v b="$1" 'BEGIN{printf "%.1f", a-b}'; }   # seconds between two date +%s.%N

if [ "$MODE" = all ]; then
section "1. launch contract: bad launches exit 2 and never write to fd 3"
mkdir -p "$W/neg"; rm -f "$W/neg"/*
cp "$W/policy.txt" "$W/neg/policy-0666.txt"; chmod 666 "$W/neg/policy-0666.txt"
head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n' > "$W/neg/key-0644"; chmod 644 "$W/neg/key-0644"
head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n' > "$W/key.seed"; chmod 600 "$W/key.seed"
ln -s /work/policy.txt "$W/neg/policy-link.txt"
neg() { # name, expected exit code, args...  (the first helper argument is given verbatim)
  local name=$1 want=$2; shift 2
  local out; out=$(podman run --rm --network=none --name pgc-helper-neg -v "$ROOT/bin:/bin-h:ro" -v "$W:/work" $GOIMG \
    /bin-h/$HARNESS_BIN sup ${RAW:-} -- /bin-h/$HBIN "$@" 2>&1)
  local code; code=$(echo "$out" | sed -n 's/^SUP EXIT code=//p')
  local wrote; wrote=$(echo "$out" | grep -c '^SUP \(S\|R\|PKT\)')
  echo "  [$name] exit=$code fd3-datagrams=$wrote : $(echo "$out" | grep -v '^SUP' | head -1 | cut -c1-150)"
  check "$name: exit $want, nothing on fd 3" test "$code" = "$want" -a "$wrote" = 0
}
ok=(--authority a.test --vpc ns/v --ca-file /work/provider-ca.pem)
neg "wrong launch word"        2 pgc-supervised-v0 "${ok[@]}" --policy /work/policy.txt --grant-file /work/grant.json
neg "no launch word"           2 --authority a.test
neg "unknown flag"             2 pgc-supervised-v2 "${ok[@]}" --policy /work/policy.txt --grant-file /work/grant.json --frobnicate 1
neg "missing value"            2 pgc-supervised-v2 "${ok[@]}" --policy /work/policy.txt --grant-file /work/grant.json --http
neg "invalid value"            2 pgc-supervised-v2 "${ok[@]}" --policy /work/policy.txt --grant-file /work/grant.json --max-connections 0
RAW=-raw
neg "no --config-fd"           2 pgc-supervised-v2 --status-fd 3
neg "settings in argv"         2 pgc-supervised-v2 --status-fd 3 --config-fd 4 "${ok[@]}"
neg "no configuration sent"    2 pgc-supervised-v2 --status-fd 3 --config-fd 4
RAW=
neg "key and grant both"       2 pgc-supervised-v2 "${ok[@]}" --policy /work/policy.txt --grant-file /work/grant.json --key-file /work/key.seed
neg "policy mode 0666"         2 pgc-supervised-v2 "${ok[@]}" --policy /work/neg/policy-0666.txt --grant-file /work/grant.json
neg "policy is a symlink"      2 pgc-supervised-v2 "${ok[@]}" --policy /work/neg/policy-link.txt --grant-file /work/grant.json
neg "key mode 0644"            2 pgc-supervised-v2 "${ok[@]}" --policy /work/policy.txt --key-file /work/neg/key-0644
neg "relative policy path"     2 pgc-supervised-v2 "${ok[@]}" --policy work/policy.txt --grant-file /work/grant.json
printf 'fd20::/64 127.0.0.1\n' > "$W/neg/policy-127001.txt"; chmod 644 "$W/neg/policy-127001.txt"
neg "policy with 127.0.0.1"    2 pgc-supervised-v2 "${ok[@]}" --policy /work/neg/policy-127001.txt --grant-file /work/grant.json
printf 'fd20::/64 127.0.1.1\nfd20::/64 127.0.1.2\n' > "$W/neg/policy-dup.txt"; chmod 644 "$W/neg/policy-dup.txt"
neg "policy duplicate prefix"  2 pgc-supervised-v2 "${ok[@]}" --policy /work/neg/policy-dup.txt --grant-file /work/grant.json
fi

section "2. supervised start: S, R and PGCS0002 packets on fd 3"
sup_start "${HF[@]}" --drain-timeout-ms 8000
check "helper reported R (listener bound)" sup_ready
suplog | grep -E '^SUP (started|S|R)$|^SUP started' | head -5
suplog | grep '^SUP PKT' | head -2
check "S precedes R" test "$(suplog | grep -E '^SUP (S|R)$' | tr '\n' ' ')" = "SUP S SUP R "
check "up on h3, bound, address from the provider" wait_field state up 15
check "bound=1" test "$(field bound)" = 1
HELPER_ADDR=$(sed -n 's/^helper_addr=//p' "$W/info")
check "address words decode to the assigned address $HELPER_ADDR" test "$(field addr)" = "$HELPER_ADDR"
check "policy generation 1, 3 rules" test "$(field policy_gen)/$(field rules)" = "1/3"
sleep 3
check "no packet failed the supervisor validation rules" test "$(suplog | grep -c '^SUP INVALID')" = 0
echo "sequence check: $(suplog | grep '^SUP PKT' | sed -n 's/.* seq=\([0-9]*\) .*/\1/p' | tr '\n' ' ' | cut -c1-80)"
check "sequence starts at 1 and increases by 1" test "$(suplog | grep '^SUP PKT' | sed -n 's/^SUP PKT seq=\([0-9]*\) .*/\1/p' | awk 'NR==1&&$1!=1{bad=1} NR>1&&$1!=p+1{bad=1} {p=$1} END{print bad+0}')" = 0

section "3. psql verify-full + SCRAM through the tunnel (peer A -> 127.0.1.17)"
out=$(tpsql 6432 -Atc "select 'client_addr='||inet_client_addr(), 'ssl='||s.ssl||' '||s.version, 'cipher='||s.cipher from pg_stat_ssl s where pid=pg_backend_pid()" 2>&1)
echo "$out"
check "query succeeded; backend saw 127.0.1.17" grep -q 'client_addr=127.0.1.17' <<<"$out"
check "TLS used" grep -q 'ssl=true TLSv1.3' <<<"$out"
check "postgres authenticated with scram-sha-256" test "$(podman logs $PG 2>&1 | grep -c 'method=scram-sha-256\|authentication: method=scram')" -gt 0
out=$(podman exec -e PGPASSWORD $PG psql -X -q "host=db.test hostaddr=127.0.0.1 port=6432 user=postgres dbname=postgres sslmode=verify-full sslrootcert=/var/lib/postgresql/certs/ca.crt" -Atc 'select 42' 2>&1 | head -2)
check "verify-full against the right name works (control)" grep -q '^42$' <<<"$out"
out=$(podman exec -e PGPASSWORD $PG psql -X -q "host=wrong.test hostaddr=127.0.0.1 port=6432 user=postgres dbname=postgres sslmode=verify-full sslrootcert=/var/lib/postgresql/certs/ca.crt" -c 'select 1' 2>&1 | head -2)
echo "wrong host name: $out"
check "verify-full refuses a wrong host name" grep -q 'does not match' <<<"$out"
sleep 2
check "sessions_accepted >= 1, closed again" test "$(field accepted)" -ge 1 -a "$(field open)" = 0

if [ "$MODE" = all ]; then
section "4. unknown peer: RST at SYN, zero backend connections"
B0=$(backend_conns); A0=$(field accepted); R0=$(field refused_policy)
echo "known peer A for contrast:   $(ctl dial fd20:0:ff:a::1)"
sleep 1
B1=$(backend_conns)
echo "unknown peer C:              $(ctl dial fd20:0:ff:c::1)"
out=$(ctl dial fd20:0:ff:c::1); echo "unknown peer C again:        $out"
sleep 2.5
B2=$(backend_conns)
echo "postgres 127.0.1.x connections offered: before=$B0 after-known-peer=$B1 after-unknown-peers=$B2"
check "peer C got ECONNREFUSED (an RST), not an accepted-then-closed connection" grep -q 'result=refused' <<<"$out"
check "known peer A reached the backend (+1)" test "$B1" = "$((B0+1))"
check "unknown peer C caused 0 backend connections" test "$B2" = "$B1"
check "refused_no_policy counter +2" test "$(field refused_policy)" = "$((R0+2))"
out=$(tpsql 6434 -c 'select 1' 2>&1 | head -2); echo "psql via peer C: $out"
check "psql as peer C fails" test -n "$out"
check "still no backend connection after psql as C" test "$(backend_conns)" = "$B2"

section "5. per-peer limit (--max-connections-per-peer 2): third connection is refused with an RST"
for i in 1 2; do ( tpsql 6432 -c "select pg_sleep(60)" >/dev/null 2>&1 & ) ; done
check "two sessions open for peer A" wait_field open 2 10
B3=$(backend_conns); P0=$(field refused_peer)
out=$(ctl dial fd20:0:ff:a::1); echo "third connection from peer A: $out"
check "third connection from A refused (RST)" grep -q 'result=refused' <<<"$out"
echo "peer D (other rule, same time):  $(ctl dial fd20:0:ff:d::1)"
sleep 2
check "refused_per_peer +1" test "$(field refused_peer)" = "$((P0+1))"
check "refused dial caused no backend connection (only D's +1)" test "$(backend_conns)" = "$((B3+1))"
pg_direct -Atc "select pg_terminate_backend(pid) from pg_stat_activity where query like 'select pg_sleep(60)%' and pid<>pg_backend_pid()" >/dev/null
check "permits come back when sessions end (open=0)" wait_field open 0 10
out=$(ctl dial fd20:0:ff:a::1); echo "peer A after the sessions ended: $out"
check "peer A admitted again" grep -q 'result=connected' <<<"$out"

kill_sleepers; wait_field open 0 10
section "6. a new configuration revokes the live session of a remapped peer"
( tpsql 6432 -c "select pg_sleep(120)" >"$W/a.out" 2>"$W/a.err"; echo $? > "$W/a.rc" ) &
( tpsql 6435 -c "select pg_sleep(120)" >"$W/d.out" 2>"$W/d.err"; echo $? > "$W/d.rc" ) &
rm -f "$W/a.rc" "$W/d.rc"
check "peer A and peer D sessions open" wait_field open 2 10
echo "backends by source: $(pg_direct -Atc "select string_agg(client_addr::text, ',' order by client_addr) from pg_stat_activity where query like 'select pg_sleep(120)%'")"
sed -i 's|^fd20:0:ff:a::/64 .*|fd20:0:ff:a::/64     127.0.1.19    # remapped: A is now 127.0.1.19|' "$W/policy.txt"
podman kill -s HUP $SUP >/dev/null
check "policy generation 2" wait_field policy_gen 2 8
check "exactly one session closed by the reload" wait_field closed_reload 1 8
for i in $(seq 50); do [ -s "$W/a.rc" ] && break; sleep 0.2; done
echo "peer A's psql: exit=$(cat $W/a.rc 2>/dev/null) stderr: $(head -c 200 $W/a.err | tr '\n' ' ')"
check "peer A's session was closed" test -s "$W/a.rc" -a "$(cat $W/a.rc)" != 0
check "peer D's session survived" test ! -s "$W/d.rc" -a "$(field open)" = 1
echo "backends by source right after the reload (postgres has not noticed yet): $(pg_direct -Atc "select string_agg(client_addr::text, ',') from pg_stat_activity where query like 'select pg_sleep(120)%'")"
A_GONE() { test "$(n_sleepers 127.0.1.17)" = 0; }
echo "(postgres notices a dead client through client_connection_check_interval=500ms, set in pg_up)"
check "backend for A is gone, D's is alive" eventually 8 A_GONE
check "D's backend is still running" test "$(n_sleepers 127.0.1.20)" = 1
out=$(tpsql 6432 -Atc 'select 1' 2>&1 | head -2); echo "new connection from A (now from 127.0.1.19): $out"
check "new connections from A use the new source (pg_hba rejects 127.0.1.19)" grep -qi 'pg_hba\|no pg_hba' <<<"$out"
cp "$W/policy.txt" "$W/policy.good"
printf 'this is not a policy\n' > "$W/policy.txt"
podman kill -s HUP $SUP >/dev/null; sleep 2
suplog | grep 'policy reload failed' | tail -1 | cut -c1-200
check "bad policy file keeps the old table (generation still 2, 3 rules)" test "$(field policy_gen)/$(field rules)" = "2/3"
check "peer D still open after the bad reload" test "$(field open)" = 1
printf 'fd20:0:ff:a::/64 127.0.1.17\nfd20:0:ff:b::/64 127.0.1.18\n' > "$W/policy.txt"   # D removed
podman kill -s HUP $SUP >/dev/null
check "removing D's rule closes its session (closed_reload=2, generation 3)" wait_field closed_reload 2 8
for i in $(seq 50); do [ -s "$W/d.rc" ] && break; sleep 0.2; done
check "peer D's psql ended" test -s "$W/d.rc" -a "$(cat $W/d.rc)" != 0
out=$(ctl dial fd20:0:ff:d::1); echo "peer D after its rule was removed: $out"
check "peer D now refused at SYN" grep -q 'result=refused' <<<"$out"
policy_default

kill_sleepers; wait_field open 0 10
section "7. EndSession mid-COPY: the COPY completes, checksums match"
SQL="copy (select g, md5(g::text), repeat('x',64) from generate_series(1,400000) g) to stdout"
pg_direct -c "$SQL" | sha256sum | cut -d' ' -f1 > "$W/copy.direct"
RC0=$(field reconnects)
( t0=$(date +%s.%N); tpsql 6432 -c "$SQL" | sha256sum | cut -d' ' -f1 > "$W/copy.tunnel"; echo "copy finished after $(awk -v a=$t0 -v b=$(date +%s.%N) 'BEGIN{printf "%.1f", b-a}') s" > "$W/copy.time" ) &
CP=$!
sleep 1.5
echo "ctl end-session -> $(ctl end-session)  (COPY still running: $(kill -0 $CP 2>/dev/null && echo yes || echo NO))"
wait $CP
cat "$W/copy.time"; echo "direct : $(cat $W/copy.direct)"; echo "tunnel : $(cat $W/copy.tunnel)"
check "sha256 of the COPY through the tunnel matches the direct COPY" test "$(cat $W/copy.direct)" = "$(cat $W/copy.tunnel)" -a -n "$(cat $W/copy.tunnel)"
sleep 2
check "the helper saw the tunnel drop and reconnect (reconnects +1)" test "$(field reconnects)" -gt "$RC0"
check "back up" wait_field state up 15
suplog | grep -E 'event.*state=(down|connecting|up)' | tail -4 | cut -c1-170

kill_sleepers; wait_field open 0 10
section "8a. SIGTERM drain: a running session finishes, new SYNs are refused, exit 0"
( tpsql 6432 -c "select pg_sleep(4), 'finished'" >"$W/dr.out" 2>"$W/dr.err"; echo $? > "$W/dr.rc" ) &
rm -f "$W/dr.rc"
check "session open" wait_field open 1 8
T0=$(date +%s.%N)
podman kill -s TERM $SUP >/dev/null
sleep 0.7
out=$(ctl dial fd20:0:ff:a::1); echo "new connection while draining: $out"
check "new connection during the drain refused" grep -q 'result=refused' <<<"$out"
check "helper exited" wait_exit 20
T1=$(date +%s.%N)
echo "exit code $(exit_code) after $(secs $T0 $T1) s; drained session: $(cat $W/dr.out | tr '\n' ' ') rc=$(cat $W/dr.rc)"
check "exit code 0" test "$(exit_code)" = 0
check "it waited for the session (>= 3 s), not the full 8 s timeout" test "$(awk -v a=$T0 -v b=$T1 'BEGIN{d=b-a; print (d>3 && d<7.5)}')" = 1
check "the session completed normally" test "$(cat $W/dr.rc)" = 0
suplog | grep '^SUP PKT' | tail -1 | cut -c1-120
check "last packet says listener unbound (bound=0, addr -)" test "$(lastpkt | tr ' ' '\n' | grep -c '^bound=0$\|^addr=-$')" = 2

section "8b. SIGTERM drain timeout: a session that outlives drain_timeout_ms is closed, exit 0"
sup_start "${HF[@]}" --drain-timeout-ms 1500
sup_ready; wait_field state up 15
( tpsql 6432 -c "select pg_sleep(120)" >"$W/dt.out" 2>"$W/dt.err"; echo $? > "$W/dt.rc" ) &
rm -f "$W/dt.rc"
check "session open" wait_field open 1 8
T0=$(date +%s.%N); podman kill -s TERM $SUP >/dev/null
check "helper exited" wait_exit 20
T1=$(date +%s.%N)
echo "exit code $(exit_code) after $(secs $T0 $T1) s"
check "exit code 0" test "$(exit_code)" = 0
for i in $(seq 50); do [ -s "$W/dt.rc" ] && break; sleep 0.2; done
echo "psql of the session closed at the deadline: exit=$(cat $W/dt.rc 2>/dev/null) $(head -c 160 $W/dt.err | tr '\n' ' ')"
check "the long session was closed (the peer got the RST before the helper exited)" test -s "$W/dt.rc" -a "$(cat $W/dt.rc)" != 0
NONE_LEFT() { test "$(n_sleepers)" = 0; }
check "no backend left" eventually 8 NONE_LEFT

section "9. Revoked: dck1 key refused with 403 -> exit 3 at once (key-file mode, fresh token per attempt)"
PUB=$(podman run --rm -v "$ROOT/bin:/bin-h:ro" -v "$W:/work" $GOIMG /bin-h/$HARNESS_BIN pubkey /work/key.seed)
echo "public key $PUB"
echo "ctl allow-key -> $(ctl allow-key $PUB)"
sup_start --key-file /work/key.seed --max-connections 8 >/dev/null
check "helper up with a dck1 token the provider verified" sup_ready
podman logs $HARNESS 2>&1 | grep 'dck1' | tail -2 | cut -c1-120
check "provider accepted dck1 (key signs per attempt)" test "$(podman logs $HARNESS 2>&1 | grep -c 'dck1 accepted')" -ge 1
out=$(tpsql 6432 -Atc "select 'dck1 session ok'" 2>&1); echo "$out"
check "traffic works on a dck1 session" grep -q 'dck1 session ok' <<<"$out"
echo "ctl deny-key -> $(ctl deny-key); ctl end-session -> $(ctl end-session)"
check "helper exited" wait_exit 30
echo "exit code $(exit_code); final packet: $(lastpkt | cut -c1-110)"
check "exit code 3 (credential revoked)" test "$(exit_code)" = 3
check "final packet carries state=revoked, transport=none" test "$(lastpkt | tr ' ' '\n' | grep -c '^state=revoked$\|^transport=none$')" = 2
check "provider refused the key" test "$(podman logs $HARNESS 2>&1 | grep -c 'dck1 refused')" -ge 1

section "9b. reconnects the gateway asks for keep the helper running (key-file mode)"
alive() { ! suplog | grep -q '^SUP EXIT'; }
reconnected() { test "$(field reconnects)" -gt "$1"; }
nreq() { ctl requests | tr ';' '\n' | grep -c " $1 " || true; }   # requests the provider answered with status $1
echo "ctl allow-key -> $(ctl allow-key $PUB)"
sup_start --key-file /work/key.seed --max-connections 8 >/dev/null
check "helper up with the key" sup_ready
check "tunnel up" wait_field state up 15

echo "-- 401 for 6 s, as for a key the gateways don't all know yet (retried for 30 s)"
RC0=$(field reconnects); N0=$(nreq 401)
echo "ctl refuse 401 -> $(ctl refuse 401); ctl end-session -> $(ctl end-session)"
sleep 6
N401=$(( $(nreq 401) - N0 )); echo "requests refused with 401: $N401"
check "the helper tried again with new tokens (>= 2 requests refused)" test "$N401" -ge 2
check "and is still running" alive
echo "ctl refuse 0 -> $(ctl refuse 0)"
check "up again once the key is accepted, without a restart" wait_field state up 15
check "counted as one reconnect" reconnected "$RC0"
suplog | grep 'Connector key refused' | tail -1 | cut -c1-170

echo "-- 503 with Retry-After: 6, as while the gateway still holds the previous session"
RC0=$(field reconnects); T0=$(date +%s%3N)
echo "ctl refuse 503 6 -> $(ctl refuse 503 6); ctl end-session -> $(ctl end-session)"
sleep 4; echo "ctl refuse 0 -> $(ctl refuse 0)"
check "up again after the delay" wait_field state up 15
check "still running" alive
REQ=$(ctl requests | tr ';' '\n' | awk -v t0="$T0" 'NF==3 && $3>=t0')
echo "$REQ" | awk -v t0="$T0" '{printf "    %s %s +%.1f s\n", $1, $2, ($3-t0)/1000}'
FIRST=$(echo "$REQ" | awk '$2==503{print $3; exit}')
NEXT=$(echo "$REQ" | awk '$2==200{print $3; exit}')
echo "first 503 to the next admitted request: $(( (NEXT - FIRST) )) ms"
check "the helper waited the 6 s it was asked to (>= 5.5 s to the next admission)" test -n "$FIRST" -a -n "$NEXT" -a "$(( NEXT - FIRST ))" -ge 5500
check "no request in between but the HTTP/2 try right after the HTTP/3 one" test "$(echo "$REQ" | awk -v f="$FIRST" '$2==503 && $3>f+1000' | grep -c . || true)" = 0
check "counted as one reconnect" reconnected "$RC0"

echo "-- SESSION_END reason 3: a newer session of the same client took over"
RC0=$(field reconnects)
echo "ctl end-session-reason 3 -> $(ctl end-session-reason 3)"
check "reconnected" eventually 15 reconnected "$RC0"
check "up" wait_field state up 15
check "still running" alive

echo "-- SESSION_END reason 2: the gateway retired the credential"
RC0=$(field reconnects)
echo "ctl end-session-reason 2 -> $(ctl end-session-reason 2)"
check "reconnected with a new token" eventually 15 reconnected "$RC0"
check "up" wait_field state up 15
check "still running" alive
suplog | grep -E 'credential retired' | tail -1 | cut -c1-170

echo "-- SESSION_END reason 1: another client took over the connector"
echo "ctl end-session-reason 1 -> $(ctl end-session-reason 1)"
check "helper exited" wait_exit 15
check "exit code 4 (session replaced)" test "$(exit_code)" = 4

section "9c. each key token opens one session, as on a gateway (key-file mode)"
# The provider spends each dck1 token it admits and answers a repeat with 503,
# token_in_use and Retry-After: 2. It spends the token before it refuses
# HTTP/3, as a gateway does when HTTP/3 fails after the authority accepted the
# token, so the HTTP/2 try of the same attempt is refused as a repeat.
HBIN_KEY=$HBIN
reused() { ctl reused; }
fallback_up() { test "$(field state)" = fallback -a "$(field transport)" = h2; }
spend_run() { # helper binary: start on HTTP/2, then let HTTP/3 back in
  HBIN=$1
  echo "ctl spend-tokens on 2 -> $(ctl spend-tokens on 2); ctl refuse-h3 503 -> $(ctl refuse-h3 503)"
  R0=$(reused); T0=$(date +%s%3N)
  sup_start --key-file /work/key.seed --max-connections 8 >/dev/null
  check "up on HTTP/2 although HTTP/3 spent the first token" eventually 20 fallback_up
  REQ=$(ctl requests | tr ';' '\n' | awk -v t0="$T0" 'NF==3 && $3>=t0')
  echo "$REQ" | awk -v t0="$T0" '{printf "    %s %s +%.1f s\n", $1, $2, ($3-t0)/1000}'
  echo "repeats refused: $(( $(reused) - R0 ))"
  out=$(tpsql 6432 -Atc "select 'spent-token session ok'" 2>&1); echo "$out"
  check "traffic works on HTTP/2" grep -q 'spent-token session ok' <<<"$out"
  R1=$(reused); T1=$(date +%s)
  echo "ctl refuse-h3 0 -> $(ctl refuse-h3 0)"
}
echo "ctl allow-key -> $(ctl allow-key $PUB)"
spend_run "$HBIN_KEY"
check "the HTTP/2 try of the first attempt was the only repeat" test "$(( R1 - R0 ))" = 1
check "moved back to HTTP/3 with a new token (move back every 30 s at first)" wait_field transport h3 75
echo "moved back after $(( $(date +%s) - T1 )) s; repeats refused since: $(( $(reused) - R1 ))"
check "no repeat on the move back" test "$(reused)" = "$R1"
RC0=$(field reconnects)
echo "ctl end-session-reason 3 -> $(ctl end-session-reason 3)"
check "a reconnect is admitted at once with a new token" eventually 10 reconnected "$RC0"
check "up on HTTP/3" wait_field transport h3 10
check "no repeat on the reconnect" test "$(reused)" = "$R1"
check "still running" alive
echo "-- the live probe (pgc-harness tokenreuse) against this provider"
sup_stop   # a probe session would replace the helper's
probe() { podman exec $HARNESS /bin-h/$HARNESS_BIN tokenreuse --authority "$AUTH" --endpoint "$ENDP" --vpc "$VPC" \
  --key-file /work/key.seed --ca-file /work/provider-ca.pem --http h2 2>&1; }
out=$(probe); echo "$out" | sed 's/^/    /'
check "with spending on, the probe reports the repeat refused" grep -q 'verdict: the gateway refused the used token' <<<"$out"
ctl spend-tokens off >/dev/null
out=$(probe); echo "$out" | sed 's/^/    /'
check "with spending off, it reports the repeat admitted" grep -q 'verdict: the gateway admitted a used token' <<<"$out"
check "the probe printed no token" test "$(grep -c 'dck1\.' <<<"$out")" = 0
if [ -n "${OLD_HBIN:-}" ]; then
  # A helper on connect-go a1272fbd, given in bin/, for contrast: it sends the
  # first token again on every move back to HTTP/3.
  echo "-- the same with $OLD_HBIN"
  spend_run "$OLD_HBIN"
  sleep 75
  echo "after 75 s: state=$(field state) transport=$(field transport) reconnects=$(field reconnects); repeats refused since HTTP/3 was let in: $(( $(reused) - R1 ))"
  suplog | grep -E 'staying on HTTP/2|token_in_use' | tail -2 | cut -c1-200
  check "the old helper is refused for sending its token again" test "$(reused)" -gt "$R1"
  check "and is still on HTTP/2" test "$(field transport)" = h2
fi
HBIN=$HBIN_KEY
ctl spend-tokens off >/dev/null; ctl refuse-h3 0 >/dev/null

section "10. own netstack dies -> exit 5 (testhooks build, SIGUSR1)"
HBIN_SAVE=$HBIN; HBIN=pg-connect-helper-testhooks
ctl bearer >/dev/null   # back to the bearer grant (section 9 switched the provider to dck1)
sup_start "${HF[@]}" --drain-timeout-ms 8000
sup_ready; wait_field state up 15
podman kill -s USR1 $SUP >/dev/null
check "helper exited" wait_exit 15
check "exit code 5" test "$(exit_code)" = 5
HBIN=$HBIN_SAVE

section "11. credentials never logged"
sup_stop
check "grant token does not appear in any helper log" test "$(grep -cF "$TOKEN" "$SUPLOG")" = 0
check "no dck1 token ('dck1.') in any helper log" test "$(grep -c 'dck1\.' "$SUPLOG")" = 0
check "the key seed does not appear in any helper log" test "$(grep -cF "$(cat $W/key.seed)" "$SUPLOG")" = 0
fi


echo
if [ $FAILS = 0 ]; then echo "ALL CHECKS PASSED"; else echo "$FAILS CHECK(S) FAILED"; fi
exit $((FAILS>0))
