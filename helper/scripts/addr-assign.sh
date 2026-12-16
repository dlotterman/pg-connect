#!/bin/bash
# A / B: address re-assignment mid-session, end to end with the standalone helper (status-fd stand-in).
#   scripts/addr-assign.sh main [h3|h2] [config...]   in-place re-assignment (connect-go main, contract 0.2)
# Configs (default: all): base lp-ka peer-ka peer-uto   (see "cfg" below). Output: work/addr/out/assign-<build>-<http>.out
# Needs scripts/addr-build.sh first. Containers pgc-addr-*; everything is removed on exit.
source "$(dirname "$0")/addr-lib.sh"
BUILDARG=${1:-main}; HTTP=${2:-h3}; shift 2 2>/dev/null || shift $# 2>/dev/null
CONFIGS=("$@"); [ ${#CONFIGS[@]} = 0 ] && CONFIGS=(base lp-ka peer-ka peer-uto)
setbuild $BUILDARG
OUT="$A/out"; mkdir -p "$OUT"; R="$A/run-assign-$BUILD-$HTTP"; rm -rf "$R"; mkdir -p "$R"
exec > >(tee "$OUT/assign-$BUILD-$HTTP.out") 2>&1
trap 'poll_stop 2>/dev/null; down' EXIT
epoch() { date -d "$1" +%s.%N; }
CLIENT_MAX=110; ROW=$(head -c 2000 /dev/zero | tr "\0" x)   # 2 KB rows: libpq buffers 8 KB, so tiny rows would never reach the wire
LPKA="keepalives=1 keepalives_idle=2 keepalives_interval=1 keepalives_count=2 tcp_user_timeout=5000"
CCCI="options='-c client_connection_check_interval=500'"

echo "### build=$BUILD ($HBIN, $HARNESS_BIN) http=$HTTP configs=${CONFIGS[*]}   $(date -u +%FT%TZ)"
sha256sum "$BIN/$HBIN" "$BIN/$HARNESS_BIN" | sed 's/^\(.\{16\}\).*bin\//\1.. /'
down; pg_up; policy; harness_start || exit 1
HARNESS_NETNS_OWNER=$PG; cli_up $PG
echo "authority=$AUTH vpc=$VPC initial helper address=$HADDR"
sup_start $SUP --http $HTTP
wait_log $SUP '^SUP R' 30 || { echo "FAIL helper never became ready"; suplog | tail -20; exit 1; }
sleep 2
echo "baseline: $(tpsql 6432 '' -At -c "select 'select ok from '||inet_client_addr()")"
pg_direct -c "drop table if exists addr_copy; create unlogged table addr_copy(t text)"
pktview $SUP | tail -1
poll_start

idx=1; OLDADDR=$HADDR
for cfg in "${CONFIGS[@]}"; do
  idx=$((idx+1)); NEWP="fd00:0:$idx::/96"; NEWADDR="fd00:0:$idx::1"
  case $cfg in
    base)     LP=""; CC=""; PEER="ka=0 uto=0" ;;                        # nothing tuned
    lp-ka)    LP="$LPKA"; CC="$CCCI"; PEER="ka=0 uto=0" ;;               # libpq keepalives + tcp_user_timeout on the psql<->bridge loopback socket, server check interval 500 ms
    peer-ka)  LP=""; CC="$CCCI"; PEER="ka=3:2:3 uto=0" ;;                # keepalive (idle 3 s, interval 2 s, count 3) on the client's own TCP endpoint across the tunnel
    peer-uto) LP=""; CC="$CCCI"; PEER="ka=0 uto=10000" ;;                # TCP_USER_TIMEOUT 10 s on the client's own TCP endpoint across the tunnel
  esac
  echo; echo "================ config $cfg: libpq extra='$LP' server='$CC' peer-side(client kernel model)='$PEER'"
  ctl peer-opts $PEER
  rm -f "$R"/c-*.{out,err}; : > "$R/events.log"
  PSQL=(podman exec -i -e PGPASSWORD $CLI timeout -s KILL $CLIENT_MAX psql -X -At)
  C="$(conn 6432 "$LP $CC")"
  ( (echo "select 'first';"; sleep 45; echo "select 'second';"; sleep 1) | "${PSQL[@]}" "$C" >"$R/c-idle.out" 2>"$R/c-idle.err"; ev "idle exit=$?" ) &
  ( "${PSQL[@]}" "$C" -c "copy (select g, repeat('x',100) from generate_series(1,100000000) g where pg_sleep(0.002) is not null) to stdout" >"$R/c-copyout.out" 2>"$R/c-copyout.err"; ev "copyout-trickle exit=$?" ) &
  ( (echo "copy addr_copy from stdin;"; while :; do echo "$ROW"; sleep 0.2; done) | "${PSQL[@]}" "$C" >"$R/c-copyin.out" 2>"$R/c-copyin.err"; ev "copyin-trickle exit=$?" ) &
  ( "${PSQL[@]}" "$C" -c "copy (select g, repeat('x',100) from generate_series(1,40000000) g) to stdout" >/dev/null 2>"$R/c-bulk.err"; ev "copyout-bulk exit=$?" ) &
  sleep 7
  echo "sessions before: helper open=$(pktview $SUP | tail -1 | grep -o 'open=[0-9]*'), backends: $(tail -1 "$R/backends.log" | cut -d' ' -f2-)"
  T0=$(now); RES=$(ctl assign $NEWP); T1=$(now)
  # `podman exec` itself costs ~2 s here, so T_assign is the harness's own timestamp of the call returning
  T0=$(epoch "$(podman logs -t $HARNESS 2>&1 | grep 'ASSIGN returned' | tail -1 | cut -d' ' -f1)")
  echo "ctl assign $NEWP -> $RES   T_assign = harness log time of Assign returning = $(date -u -d @$T0 +%T.%N | cut -c1-12)"
  # wait for the four clients (each ends by itself or is killed after CLIENT_MAX s)
  for i in $(seq $((CLIENT_MAX*2+20))); do [ "$(grep -c exit= "$R/events.log")" -ge 4 ] && break; sleep 0.5; done
  echo "--- clients (seconds after T_assign; exit 137 = still blocked, killed by the ${CLIENT_MAX}s harness timeout):"
  while read -r t what; do echo "  $(rel $t $T0)  $what"; done < "$R/events.log"
  for f in idle copyout copyin bulk; do echo "  [$f] stderr: $(head -c 220 $R/c-$f.err | tr '\n' ' ')"; done
  echo "--- peer-side (modelled client kernel) bridge connection ends, from the harness log:"
  podman logs -t $HARNESS 2>&1 | grep 'bridge copy ended' | while read -r ts rest; do e=$(epoch "$ts"); awk -v e="$e" -v t="$T0" 'BEGIN{exit !(e>t-1)}' && echo "  $(rel $e $T0)  $(echo "$rest" | grep -o 'after=[^ ]* err=.*' | cut -c1-110)"; done
  echo "--- backends on PostgreSQL (pg_stat_activity, client 127.0.1.17), seconds after T_assign:"
  awk -v t="$T0" '$1>=t-1.5 && $1<=t+8 {ts=$1; $1=""; printf "  %+.1f %s\n", ts-t, substr($0, 1, 150)}' "$R/backends.log" | head -22
  z=$(awk -v t="$T0" '$1>=t && $2==0 {printf "%.1f", $1-t; exit}' "$R/backends.log")
  echo "  => first poll with 0 tunnel backends: ${z:-never (still alive at end of the run)} s after the assign"
  echo "--- helper status words, 1 s samples around the assign (state/transport, bound=w10, addr=w11,12, open=w13, closed_addr=w23, dropped=w9):"
  pktview $SUP | awk -v t="$(date -d @$T0 +%H:%M:%S)" '{print}' > "$R/pkts.txt"
  python3 -I - "$R/pkts.txt" "$T0" <<'PY'
import sys,datetime
lines=open(sys.argv[1]).read().splitlines(); t0=float(sys.argv[2])
base=datetime.datetime.utcfromtimestamp(t0)
for l in lines:
    hh=l.split()[0].split('.')[0]
    try:
        h=datetime.datetime.strptime(hh,"%H:%M:%S").replace(year=base.year,month=base.month,day=base.day)
    except Exception: continue
    d=(h-base).total_seconds()
    if -3<=d<=10 or abs(d-20)<1: print("  %+5.1f %s"%(d,l.split(' ',1)[1]))
PY
  echo "--- helper log after the assign (quic-go buffer noise removed):"
  suplog $SUP | grep -v 'SUP PKT\|receive buffer\|UDP buffer' | while read -r ts rest; do e=$(epoch "$ts"); awk -v e="$e" -v t="$T0" 'BEGIN{exit !(e>t-1)}' && echo "  $(rel $e $T0)  $(echo "$rest" | cut -c1-230)"; done | head -14
  echo "--- harness provider view: $(ctl requests)"
  echo "--- new connection after the change: $(tpsql 6432 '' -At -c "select 'ok from '||inet_client_addr()||' '||now()" 2>&1 | head -1)"
  echo "--- old address $OLDADDR: $(ctl dial-to fd20:0:ff:a::1 ${OLDADDR:-$HADDR} 2>&1)"
  echo "--- new address $NEWADDR: $(ctl dial-to fd20:0:ff:a::1 $NEWADDR 2>&1)"
  OLDADDR=$NEWADDR
  pg_direct -At -c "select pg_terminate_backend(pid) from pg_stat_activity where client_addr='127.0.1.17'" >/dev/null
  sleep 3
  echo "--- end of config: helper: $(pktview $SUP | tail -1 | grep -o 'state=[^ ]* bound=[^ ]* addr=[^ ]* open=[0-9]*  *accepted=[0-9]*  *closed_addr=[0-9]*  *reconnects=[0-9]*')"
done
echo; echo "helper alive at the end: $(podman exec $SUP true 2>/dev/null && suplog $SUP | grep -c 'SUP EXIT') exit lines"
