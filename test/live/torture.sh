#!/bin/bash
# Torture matrix against Datum Connect's self-serve MASQUE path (see docs/research/connect-findings.md).
#   CASES (default a b c d e f g h): a two clients + admission narrowing   b one client, two destinations (+ Compute)
#   c server helper/PG restart cycles  d client cycles  e session replacement  f revocation  g Connector recreate
#   h h3 vs h2 under load + 8 MiB each way
# Objects: pgc-live-{db1,db2,cli1,cli2} (Connector + ConnectNetworkBinding), gateway pgc-live (created if missing, never deleted).
# KEEP=1 leaves objects/containers in place. Results: test/live/work/torture.out and torture.tsv (case, result, detail).
# Prereqs: see run.sh header (build helper, connectd at test/live/work/connectd).
set -uo pipefail
. "$(dirname "$0")/lib.sh"
exec > >(tee -a "$W/torture.out") 2>&1
CASES=${CASES:-abcdefghk}
HELPER_CYCLES=${HELPER_CYCLES:-10}; PG_CYCLES=${PG_CYCLES:-5}; CLI_CYCLES=${CLI_CYCLES:-10}
TSV="$W/torture.tsv"; : > "$TSV"
on() { [[ $CASES == *$1* ]]; }
rec() { printf '%s\t%s\t%s\n' "$1" "$2" "$3" >> "$TSV"; echo "RESULT  $1  $2  $3"; }
hdr() { echo; echo "== $1  $(date -u +%FT%TZ)"; }
trap '[ "${KEEP:-0}" = 1 ] || { down_all; for n in db1 db2 cli1 cli2; do rm_binding $n >/dev/null 2>&1; rm_connector $n >/dev/null 2>&1; done; }' EXIT
[ -x "$CONNECTD" ] || { echo "missing $CONNECTD"; exit 2; }
SIP=127.0.1.17; SIP2=127.0.1.18
# pg_connect_stats() is all-NULL until the current helper generation has sent its first packet, which can be a moment
# after pg_connect_ready(); an immediate read gives an empty address (a false 'address changed'). Poll for a value.
addr_now() { local a; for i in $(seq 100); do a=$(pstat "$1" 'host(address)' 2>/dev/null); [ -n "$a" ] && { echo "$a"; return; }; sleep 0.1; done; echo "(no stats)"; }
# addresses the helper itself logged at each 'tunnel up' (ground truth, independent of the stats read)
logged_addrs() { podman logs "$(pgname "$1")" 2>&1 | grep -o 'tunnel up.*address=[0-9a-f:]*' | sed 's/.*address=//' | sort | uniq -c | tr '\n' ' '; }
slog() { podman logs "$(pgname "$1")" 2>&1 | grep -E 'lifecycle|pg-connect-helper' | grep -vi 'token\|credential'; }
rate() { python3 -I -c "import sys;print(round(float(sys.argv[1])/float(sys.argv[2]),2))" "$1" "$2"; }
bytes_down() { cpsql "$1" "$2" "copy (select repeat(md5(i::text),32) from generate_series(1,8192) i) to stdout" "$3" | wc -c; }
bytes_up() { # cli addr dbca -> loads 6 MiB (8 MiB base64) into live_sink
  podman exec -e PGPASSWORD=live "$(cliname "$1")" sh -c "head -c 6291456 /dev/urandom | base64 -w 1024 | psql -X -q \"host=db.live hostaddr=$2 user=postgres dbname=postgres sslmode=verify-full sslrootcert=/ca/$3-ca.crt\" -c \"copy live_sink from stdin\""; }

# ---------------- bring-up (A3-A4) ----------------
hdr "setup: gateway, Connectors, bindings"
dc get connectgateways.connect.datumapis.com "$GATEWAY" >/dev/null 2>&1 || { echo "creating gateway"; mk_gateway; }
tg=$(wait_cond connectgateways.connect.datumapis.com "$GATEWAY" Ready 1200) && echo "gateway Ready (waited $tg s)" || { rec setup FAIL "gateway not Ready"; exit 1; }
T0=$(now)
NODES=${NODES:-db1 db2 cli1 cli2}; SERVERS=${SERVERS:-db1 db2}
for n in $NODES; do mk_connector $n; done
for n in $NODES; do mk_binding $n; done
for n in $NODES; do
  t=$(wait_binding $n ${BIND_TIMEOUT:-900}) || { rec setup FAIL "binding $n not Ready after ${BIND_TIMEOUT:-900}s"; exit 1; }
  load_binding $n
  echo "  $n Ready: create->Ready $(bind_latency $n) s (server clock; waited $t s here) authority=$B_AUTH vpc=$B_VPC address=$B_ADDR prefix=$B_PFX96 routes=$B_ROUTES location=$B_LOC mtu=$B_MTU policyRevision=$B_REV"
  dc get connectnetworkbindings.connect.datumapis.com "$PFX-$n" -o jsonpath='{.status}' > "$W/status-$n.json"
done
rec setup PASS "all four bindings Ready"

hdr "servers: db1 and db2 (two PostgreSQL containers, two Connectors)"
for n in $SERVERS; do t0=$(now); pg_up $n $n $SIP; echo "  $n first ready after $(since "$t0") s (incl. build)"; done
for n in $SERVERS; do
  check "$n tunnel up" '[ "$(pstat $n "state in ('"'"'up'"'"','"'"'fallback'"'"') and address is not null")" = t ]'
  echo "  $n address=$(pstat $n 'host(address)') transport=$(pstat $n transport) setup_latency_ms=$(pstat $n setup_latency_ms)"
done
A1=$(addr_now db1); A2=$([[ " $SERVERS " == *" db2 "* ]] && addr_now db2)
B_PFX96=; load_binding cli1 2>/dev/null; P1=${B_PFX96:-$B_NET}; B_PFX96=; load_binding cli2 2>/dev/null; P2=${B_PFX96:-$B_NET}
for n in $SERVERS; do set_policy $n "$P1 $SIP
$P2 $SIP2"; done
for n in $SERVERS; do psql_srv $n "create table if not exists live_sink(t text)" >/dev/null; done

# ---------------- a ----------------
if on a; then
  hdr "a. two clients concurrently against db1"
  cli_up cli1; cli_up cli2
  t1=$(cli_wait cli1) || t1=FAIL; t2=$(cli_wait cli2) || t2=FAIL
  C1=$(cli_addr cli1); C2=$(cli_addr cli2); echo "  cli1 attached $t1 s addr=$C1; cli2 attached $t2 s addr=$C2"
  echo "  first data through the tunnel: cli1 $(cli_data cli1 $A1 db1 120 || echo TIMEOUT) s, cli2 $(cli_data cli2 $A1 db1 120 || echo TIMEOUT) s after attach"
  check "distinct addresses in distinct /96s" '[ -n "$C1" ] && [ -n "$C2" ] && [ "$C1" != "$C2" ] && [ "$P1" != "$P2" ]'
  t0=$(now); pids=(); for c in cli1 cli2; do ( for i in $(seq 20); do cpsql $c $A1 "select inet_client_addr()" db1; done | sort | uniq -c > "$W/a-$c.out" ) & pids+=($!); done; wait "${pids[@]}"
  echo "  20 queries each, concurrent: $(since "$t0") s; sources: cli1=[$(tr -s ' \n' ' ' < "$W/a-cli1.out")] cli2=[$(tr -s ' \n' ' ' < "$W/a-cli2.out")]"
  check "both clients served concurrently (sources .17 / .18)" 'grep -q "20 $SIP\$" "$W/a-cli1.out" && grep -q "20 $SIP2\$" "$W/a-cli2.out"'
  set_policy db1 "$P1 $SIP"
  check "policy narrowed to cli1's /96: cli1 still works" '[ "$(cpsql cli1 $A1 "select 1" db1)" = 1 ]'
  r0=$(pstat db1 refused_no_policy)
  check "policy narrowed to cli1's /96: cli2 refused" '! CT=8 cpsql cli2 $A1 "select 1" db1 2>/dev/null'
  sleep 1.5; echo "  refused_no_policy $r0 -> $(pstat db1 refused_no_policy)"
  check "refusal counted" '[ "$(pstat db1 refused_no_policy)" -gt "$r0" ]'
  set_policy db1 "$P1 $SIP
$P2 $SIP2"
  check "policy restored: cli2 works again" '[ "$(cpsql cli2 $A1 "select inet_client_addr()" db1)" = $SIP2 ]'
  [ $fails = 0 ] && rec a PASS "distinct /96; narrowing refuses cli2" || rec a FAIL "see output"
fi

# ---------------- b ----------------
if on b; then
  hdr "b. one client, two destinations (+ Compute workload)"
  podman inspect -f '{{.State.Running}}' "$(cliname cli1)" 2>/dev/null | grep -q true || { cli_up cli1; cli_wait cli1 >/dev/null; }
  f0=$fails; echo "  data path cli1->db1 after $(cli_data cli1 $A1 db1 120 || echo TIMEOUT) s"
  check "cli1 -> db1 ($A1)" '[ "$(cpsql cli1 $A1 "select current_setting('"'"'server_version'"'"')" db1)" != "" ]'
  check "cli1 -> db2 ($A2)" '[ "$(cpsql cli1 $A2 "select current_setting('"'"'server_version'"'"')" db2)" != "" ]'
  check "db1 and db2 have different addresses" '[ "$A1" != "$A2" ]'
  t0=$(now); for i in 1 2 3 4 5 6; do cpsql cli1 $A1 "select 1" db1 >/dev/null; cpsql cli1 $A2 "select 1" db2 >/dev/null; done; echo "  12 alternating connects: $(since "$t0") s"
  W_ADDR=${WORKLOAD_ADDR:-}
  if [ -n "$W_ADDR" ]; then
    for a in $W_ADDR; do for port in 8080 80 22; do
      r=$(podman exec "$(cliname cli1)" timeout 6 python3 -I -c "
import socket,sys,time
t=time.time(); s=socket.socket(socket.AF_INET6); s.settimeout(4)
try: s.connect((sys.argv[1],int(sys.argv[2]))); print('connected')
except Exception as e: print(type(e).__name__, e)
print(round(time.time()-t,2),'s')" "$a" $port 2>&1 | tr '\n' ' '); echo "  compute $a:$port -> $r"; done; done
  else echo "  no WORKLOAD_ADDR given; Compute probe skipped"; fi
  echo "  AAAA lookups against the private resolver fd53::53 (rcode / answers):"
  for nm in ${DNS_NAMES:-}; do   # DNS_NAMES: names to look up, e.g. <instance>.instances.datum.internal
    r=$(podman exec "$(cliname cli1)" python3 -I -c "
import socket,struct,sys
q=b''.join(bytes([len(p)])+p.encode() for p in sys.argv[1].split('.'))+b'\\0'
pkt=struct.pack('>HHHHHH',0x1234,0x0100,1,0,0,0)+q+struct.pack('>HH',28,1)
s=socket.socket(socket.AF_INET6,socket.SOCK_DGRAM); s.settimeout(4)
try:
    s.sendto(pkt,('fd53::53',53)); d=s.recv(1500); print('rcode',d[3]&15,'answers',struct.unpack('>H',d[6:8])[0])
except Exception as e: print(type(e).__name__)" "$nm" 2>&1 | tr '\n' ' '); echo "    $nm -> $r"
  done
  for a in $W_ADDR; do
    r=$(podman exec "$(cliname cli1)" python3 -I -c "
import socket,struct,sys,time
s=socket.socket(socket.AF_INET6,socket.SOCK_RAW,socket.IPPROTO_ICMPV6); s.settimeout(3)
s.sendto(struct.pack('>BBHHH',128,0,0,0x77,1)+b'pgc',(sys.argv[1],0,0,0)); t=time.time()
try: d=s.recv(1500); print('reply type',d[0],round(time.time()-t,3),'s')
except Exception as e: print(type(e).__name__)" $a 2>&1 | tr '\n' ' '); echo "    ICMPv6 echo $a -> $r"
  done
  [ $fails = $f0 ] && rec b PASS "two destinations reachable" || rec b FAIL "see output"
fi

# ---------------- c ----------------
if on c; then
  hdr "c. server close/open: $HELPER_CYCLES helper kills, $PG_CYCLES PostgreSQL restarts"
  podman inspect -f '{{.State.Running}}' "$(cliname cli1)" 2>/dev/null | grep -q true || { cli_up cli1; cli_wait cli1 >/dev/null; }
  A0=$(pstat db1 'host(address)'); same=0; ok=0
  for i in $(seq $HELPER_CYCLES); do
    mode=rapid; [ $i -le ${SPACED:-4} ] && { mode=spaced; echo "  (spaced: idle 65 s so the supervisor backoff resets)"; sleep 65; }
    old=$(helper_pid db1); tk=$(now); podman exec "$(pgname db1)" kill -9 "$old"
    for j in $(seq 1200); do p=$(helper_pid db1); [ -n "$p" ] && [ "$p" != "$old" ] && ready db1 && break; sleep 0.1; done
    t=$(since "$tk"); a=$(addr_now db1); [ "$a" = "$A0" ] && same=$((same+1))
    td=$(cli_data cli1 "$A0" db1 120) && ok=$((ok+1)) || td=TIMEOUT
    echo "  kill $i ($mode): ready after $t s, addr_same=$([ "$a" = "$A0" ] && echo y || echo n), first psql through tunnel ${td} s after the kill"
  done
  echo "  helper kills: address unchanged $same/$HELPER_CYCLES, psql ok $ok/$HELPER_CYCLES; helper-logged 'tunnel up' addresses so far (count address): $(logged_addrs db1)"
  slog db1 | grep -iE '503|held|previous|replaced|backoff|helper_exit' | tail -15 | sed 's/^/  log: /'
  hok=$ok; pok=0; psame=0
  for i in $(seq $PG_CYCLES); do
    tk=$(now); t=$(pg_restart db1 240) || t=TIMEOUT; a=$(addr_now db1); [ "$a" = "$A0" ] && psame=$((psame+1))
    td=$(cli_data cli1 "$A0" db1 120) && pok=$((pok+1)) || td=TIMEOUT
    echo "  PG restart $i: restart->pg_connect_ready $t s, addr_same=$([ "$a" = "$A0" ] && echo y || echo n), first psql ${td} s after ready"
  done
  echo "  helper-logged 'tunnel up' addresses (count address): $(logged_addrs db1)"
  echo "  PG restarts: address unchanged $psame/$PG_CYCLES, psql ok $pok/$PG_CYCLES"
  [ $hok = $HELPER_CYCLES ] && [ $pok = $PG_CYCLES ] && rec c PASS "helper kills ok $hok/$HELPER_CYCLES, PG restarts ok $pok/$PG_CYCLES, helper-kill addr same $same/$HELPER_CYCLES, PG-restart addr same $psame/$PG_CYCLES (helper-logged addrs: $(logged_addrs db1))" || rec c FAIL "helper $hok/$HELPER_CYCLES, PG $pok/$PG_CYCLES"
fi

# ---------------- d ----------------
if on d; then
  hdr "d. client close/open: $CLI_CYCLES cycles of cli1 (3 rapid)"
  podman inspect -f '{{.State.Running}}' "$(cliname cli1)" 2>/dev/null | grep -q true || { cli_up cli1; cli_wait cli1 >/dev/null; }
  ok=0; same=0; CA0=$(cli_addr cli1); : > "$W/d.tsv"
  for i in $(seq $CLI_CYCLES); do
    mode=normal; [ $i -le 3 ] && mode=rapid
    tk=$(now)
    if [ $mode = rapid ]; then podman rm -f -t 0 "$(cliname cli1)" >/dev/null; else podman stop -t 10 "$(cliname cli1)" >/dev/null; sleep 2; fi
    t_run=$(now); cli_up cli1; tw=$(cli_wait cli1 180) || tw=FAIL; ta=$(cli_attach_secs cli1)
    a=$(cli_addr cli1); [ "$a" = "$CA0" ] && same=$((same+1))
    q=$(cli_data cli1 $A1 db1 180) && ok=$((ok+1)) || q=TIMEOUT
    c503=$(podman logs "$(cliname cli1)" 2>&1 | grep -c 'provider refused the h3 request: 503')
    delays=$(podman logs "$(cliname cli1)" 2>&1 | grep -o 'retry_in=[0-9]*s' | sed 's/retry_in=//' | tr '\n' ',')
    echo "  cycle $i ($mode): container start -> tunnel up ${ta:-never} s (from container logs; stop+start total $(since "$tk") s); h3 503 refusals=$c503 retry delays=[${delays}]; first psql ${q} s after attach; addr_same=$([ "$a" = "$CA0" ] && echo y || echo n)"; echo "$i $mode ${ta:-NA} $c503 $q" >> "$W/d.tsv"
  done
  podman logs "$(cliname cli1)" 2>&1 | grep -iE '503|held|reconnecting' | tail -5 | sed 's/^/  log: /'
  [ $ok = $CLI_CYCLES ] && rec d PASS "psql ok $ok/$CLI_CYCLES, address same $same" || rec d FAIL "psql ok $ok/$CLI_CYCLES"
fi

# ---------------- e ----------------
if on e; then
  hdr "e. session replacement: second process with db1's key"
  podman inspect -f '{{.State.Running}}' "$(cliname cli1)" 2>/dev/null | grep -q true || { cli_up cli1; cli_wait cli1 >/dev/null; }
  load_binding db1; ST0=$(pstat db1 state); tk=$(now)
  IC=$PFX-intruder; podman rm -f -t 3 $IC >/dev/null 2>&1
  "${RUN[@]}" --name $IC --cap-add NET_ADMIN --device /dev/net/tun -v "$CONNECTD:/connectd:ro" -v "$SEC:/sec:ro" --entrypoint /connectd "$IMG" tunnel \
    -key-file /sec/db1.key -authority "$B_AUTH" -vpc "$B_VPC" -allow-address "$B_PFX96" -allow-route "$B_ROUTES" >/dev/null
  for j in $(seq 300); do [ "$(podman inspect -f '{{.State.Running}}' $IC)" = false ] && break; podman logs $IC 2>&1 | grep -q 'msg=attached' && break; sleep 0.2; done
  echo "  intruder after $(since "$tk") s: $(podman logs $IC 2>&1 | grep -E 'attached|stopped|down' | tail -2 | tr '\n' ' ')"
  sleep 8
  echo "  db1 after 8 s: ready=$(psql_srv db1 'select pg_connect_ready()' 2>&1) state=$(pstat db1 state 2>&1) transport=$(pstat db1 transport 2>&1) reconnects=$(pstat db1 reconnects 2>&1)"
  slog db1 | tail -6 | sed 's/^/  log: /'
  echo "  intruder container still running: $(podman inspect -f '{{.State.Running}} exit={{.State.ExitCode}}' $IC)"
  podman stop -t 5 $IC >/dev/null 2>&1; podman rm -f $IC >/dev/null 2>&1
  tk=$(now); psql_srv db1 "select pg_reload_conf()" >/dev/null
  t=$(wait_ready db1 120) || t=TIMEOUT; echo "  after stopping the intruder (+reload): ready in $t s; log:"
  slog db1 | tail -4 | sed 's/^/  log: /'
  [ -n "$(cli_data cli1 "$(pstat db1 'host(address)')" db1 60)" ] || true
  check "extension recovered (ready) after the intruder stopped" '[ "$t" != TIMEOUT ]'
  check "psql works again" '[ "$(cpsql cli1 $(pstat db1 "host(address)") "select 1" db1)" = 1 ]'
  [ "$t" != TIMEOUT ] && rec e PASS "recovered in $t s" || rec e FAIL "no recovery"
fi

# ---------------- f ----------------
if on f; then
  hdr "f. revocation during a long query (cli1 binding deleted)"
  podman inspect -f '{{.State.Running}}' "$(cliname cli1)" 2>/dev/null | grep -q true || { cli_up cli1; cli_wait cli1 >/dev/null; }
  load_binding cli1; BP=$B_PFX96; BA=$B_ADDR
  ( podman exec -e PGPASSWORD=live "$(cliname cli1)" psql -X -qAt "host=db.live hostaddr=$A1 user=postgres dbname=postgres sslmode=verify-full sslrootcert=/ca/db1-ca.crt keepalives_idle=3 keepalives_interval=2 keepalives_count=3 tcp_user_timeout=10000" -c "select pg_sleep(180)" > "$W/f-psql.out" 2>&1; echo "psql_exit=$? at $(date +%s.%N)" >> "$W/f-psql.out" ) &
  fpid=$!
  sleep 5; echo "  backend sleeping: $(psql_srv db1 "select count(*) from pg_stat_activity where query like 'select pg_sleep%' and pid<>pg_backend_pid()")"
  tdel=$(now); echo "  deleting binding at $(date -u +%T)"; rm_binding cli1
  pdone=""; cdone=""
  for j in $(seq 400); do
    [ -z "$cdone" ] && [ "$(podman inspect -f '{{.State.Running}}' "$(cliname cli1)")" = false ] && cdone=$(since $tdel)
    [ -z "$pdone" ] && grep -q psql_exit "$W/f-psql.out" && pdone=$(since $tdel)
    [ -n "$cdone" ] && [ -n "$pdone" ] && break; sleep 0.5
  done
  echo "  connectd exited after: ${cdone:-never(120s)} s, exit code $(podman inspect -f '{{.State.ExitCode}}' "$(cliname cli1)"); psql ended after: ${pdone:-never} s"
  podman logs "$(cliname cli1)" 2>&1 | grep -E 'stopped|down|refus|attached' | tail -4 | sed 's/^/  cli: /'
  sed 's/^/  psql: /' "$W/f-psql.out" | head -4; kill $fpid 2>/dev/null
  echo "  server backend after: $(psql_srv db1 "select count(*) from pg_stat_activity where query like 'select pg_sleep%' and pid<>pg_backend_pid()") still sleeping"
  echo "  binding gone after $(wait_gone connectnetworkbindings.connect.datumapis.com $PFX-cli1 120 || echo TIMEOUT) s"
  tr=$(now); mk_binding cli1; t=$(wait_binding cli1 600) || t=TIMEOUT; echo "  binding recreated; Ready after $t s"; load_binding cli1
  echo "  /96 before=$BP after=$B_PFX96 (address $BA -> $B_ADDR)"
  podman rm -f -t 3 "$(cliname cli1)" >/dev/null; cli_up cli1; ta=$(cli_wait cli1 300) || ta=FAIL
  echo "  fresh connectd attached $ta s after start (total from recreate: $(since $tr) s); first psql $(cli_data cli1 $A1 db1 120 || echo TIMEOUT) s after attach"
  check "same /96 after recreating the binding" '[ "$BP" = "$B_PFX96" ]'
  [ -n "$cdone" ] && rec f PASS "dropped in ${cdone}s (connectd), psql ${pdone:-never}s; /96 same=$([ "$BP" = "$B_PFX96" ] && echo y || echo n); reconnect ${ta}s" || rec f FAIL "tunnel not revoked within 200 s"
fi

# ---------------- g ----------------
if on g; then
  hdr "g. Connector delete/recreate with the same key (db2)"
  load_binding db2; GP=$B_PFX96; GA=$(addr_now db2); echo "  before: binding prefix=$GP helper addr=$GA state=$(pstat db2 state)"
  td=$(now); echo "  deleting Connector at $(date -u +%T)"; rm_connector db2 >/dev/null
  echo "  connector gone after $(wait_gone connectors.connect.datumapis.com $PFX-db2 120 || echo TIMEOUT) s"
  last=""; for i in $(seq 60); do cur="ready=$(psql_srv db2 'select pg_connect_ready()' 2>&1) state=$(pstat db2 state 2>&1) stale=$(pstat db2 stale 2>&1)"; [ "$cur" != "$last" ] && echo "  +$(since $td)s $cur"; last=$cur; sleep 3; done
  echo "  binding after the Connector went: $(dc get connectnetworkbindings.connect.datumapis.com $PFX-db2 --no-headers 2>&1 | tr -s ' ') conditions=$(dc get connectnetworkbindings.connect.datumapis.com $PFX-db2 -o jsonpath='{.status.conditions[0].reason}/{.status.conditions[0].status}' 2>&1)"
  slog db2 | grep -E 'helper_exit|child_forked|retry' | tail -8 | sed 's/^/  log: /'
  tr=$(now); mk_connector db2 2>&1 | sed 's/^/  create: /'
  t=$(wait_binding db2 ${GWAIT:-180}) && echo "  binding Ready again by itself after $t s" || { echo "  binding did NOT recover on its own in ${GWAIT:-180} s (conditions: $(dc get connectnetworkbindings.connect.datumapis.com $PFX-db2 -o jsonpath='{.status.conditions[0].reason}'))"
    rm_binding db2 >/dev/null; wait_gone connectnetworkbindings.connect.datumapis.com $PFX-db2 120 >/dev/null; tb=$(now); mk_binding db2 >/dev/null
    t=$(wait_binding db2 900) && echo "  recreated binding Ready after $t s (server clock $(bind_latency db2) s)" || echo "  recreated binding not Ready after 900 s"; }
  load_binding db2; echo "  after: prefix=$B_PFX96 (before $GP) address=$B_ADDR policyRevision=$B_REV; total from Connector recreate $(since $tr) s"
  tw=$(wait_ready db2 300) && echo "  pg_connect_ready true $tw s later (supervisor retry cadence applies)" || echo "  pg_connect_ready not true within 300 s"
  echo "  helper addr now=$(addr_now db2); helper-logged addrs: $(logged_addrs db2)"
  [ "$B_PFX96" = "$GP" ] && [ "$(addr_now db2)" = "$GA" ] && rec g PASS "same /96 $GP and address $GA after Connector recreate; total $(since $tr) s" || rec g FAIL "prefix/address changed ($GP -> $B_PFX96)"
fi

# ---------------- k ----------------
if on k; then
  hdr "k. server-side backend after revocation: does the pg_sleep backend ever end? (cli1 binding deleted)"
  podman inspect -f '{{.State.Running}}' "$(cliname cli1)" 2>/dev/null | grep -q true || { cli_up cli1; cli_wait cli1 >/dev/null; }
  A1=$(addr_now db1)
  ( podman exec -e PGPASSWORD=live "$(cliname cli1)" psql -X -qAt "host=db.live hostaddr=$A1 user=postgres dbname=postgres sslmode=verify-full sslrootcert=/ca/db1-ca.crt" -c "select pg_sleep(1500)" >/dev/null 2>&1 ) &
  kpid=$!; sleep 5
  nb() { psql_srv db1 "select count(*) from pg_stat_activity where query like 'select pg_sleep(1500)%' and pid<>pg_backend_pid()"; }
  echo "  backends sleeping: $(nb); client_connection_check_interval=$(psql_srv db1 'show client_connection_check_interval'); helper keepalive=15 s x3 probes"
  tdel=$(now); echo "  deleting cli1 binding at $(date -u +%T)"; rm_binding cli1 >/dev/null
  cdone=""; bend=""
  for j in $(seq $(( ${KMAX:-420} / 3 ))); do
    [ -z "$cdone" ] && [ "$(podman inspect -f '{{.State.Running}}' "$(cliname cli1)")" = false ] && { cdone=$(since $tdel); echo "  client tunnel (connectd) exited after $cdone s"; }
    [ -z "$bend" ] && [ "$(nb)" = 0 ] && { bend=$(since $tdel); echo "  server backend ended after $bend s from the delete"; break; }
    sleep 3
  done
  [ -z "$bend" ] && echo "  server backend STILL sleeping $(since $tdel) s after the delete (limit ${KMAX:-420} s); sessions open per helper log: $(podman logs "$(pgname db1)" 2>&1 | grep -c 'msg=session peer') opened, $(podman logs "$(pgname db1)" 2>&1 | grep -c 'session closed') closed"
  kill $kpid 2>/dev/null; echo "  backend count at end: $(nb)"
  [ -n "$bend" ] && rec k PASS "backend ended ${bend}s after delete (client dropped ${cdone:-?}s)" || rec k FAIL "backend still alive after ${KMAX:-420}s"
  [ "${KRECREATE:-0}" = 1 ] && { echo "  binding gone after $(wait_gone connectnetworkbindings.connect.datumapis.com $PFX-cli1 120 || echo TIMEOUT) s"; mk_binding cli1 >/dev/null; wait_binding cli1 900 >/dev/null; }
fi

# ---------------- h ----------------
if on h; then
  hdr "h. h3 vs h2 on the server under load (clients: ${HCLIS:-cli1 cli2})"
  HCLIS=${HCLIS:-cli1 cli2}; HC=${HCLIS%% *}
  for c in $HCLIS; do podman inspect -f '{{.State.Running}}' "$(cliname $c)" 2>/dev/null | grep -q true || { cli_up $c; cli_wait $c >/dev/null; }; done
  set_policy db1 "$B_NET $SIP"
  for h in h3 h2; do
    psql_srv db1 "alter system set pg_connect.http = '$h'" >/dev/null; t=$(pg_restart db1) || t=TIMEOUT; A1=$(addr_now db1)
    echo "  server $h: ready $t s transport=$(pstat db1 transport) addr=$A1; first data $(cli_data $HC $A1 db1 60 || echo TIMEOUT) s"
    t0=$(now); pids=(); for c in $HCLIS; do ( for i in $(seq 30); do cpsql $c $A1 "select 1" db1 >/dev/null || echo FAIL; done > "$W/h-$c.out" ) & pids+=($!); done; wait "${pids[@]}"
    echo "  $h concurrent $(echo $HCLIS | wc -w)x30 connects: $(since "$t0") s, failures=$(cat $(for c in $HCLIS; do echo "$W/h-$c.out"; done) | grep -c FAIL)"
    t0=$(now); n=$(bytes_down $HC $A1 db1); td=$(since "$t0"); echo "  $h 8 MiB down: $n bytes in $td s ($(rate "$n" "$td") B/s)"
    t0=$(now); bytes_up $HC $A1 db1; echo "  $h 8 MiB up (8 MiB of base64 text): $(since "$t0") s rc=$?"
    check "$h: transport reported" '[ "$(pstat db1 transport)" = '"$h"' ]'
    check "$h: 8 MiB down ok" '[ "$n" -gt 8000000 ]'
    pstat db1 "'dropped='||tunnel_packets_dropped||' reconnects='||reconnects||' accepted='||sessions_accepted" | sed 's/^/  stats: /'
  done
  psql_srv db1 "alter system set pg_connect.http = 'auto'" >/dev/null; pg_restart db1 >/dev/null
  rec h "$([ $fails = 0 ] && echo PASS || echo CHECK)" "see output"
fi

hdr "secrets in logs"
all=$(for c in $(podman ps -a --format '{{.Names}}' | grep "^$PFX-"); do podman logs $c 2>&1; done)
for k in db1 db2 cli1 cli2; do check "$k private key absent from all container logs" '! grep -qF "$(cat "$SEC/$k.key")" <<<"$all"'; done
check "no dck1 token in logs" '! grep -q "dck1\." <<<"$all"'
echo; echo "SUMMARY"; cat "$TSV"; echo "failed checks: $fails"
