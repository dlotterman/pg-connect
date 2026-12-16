#!/bin/bash
# C (standalone): session replacement. A second helper with the SAME credential joins the same provider.
#   scripts/addr-replace.sh main [h3|h2] [observe-seconds]   the first helper should get ErrReplaced -> exit 4
# Both helpers run under the status-fd stand-in (which does NOT restart them), so this shows the helper's own behaviour.
# Output: work/addr/out/replace-<build>-<http>.out
source "$(dirname "$0")/addr-lib.sh"
BUILDARG=${1:-main}; HTTP=${2:-h3}; OBS=${3:-90}
setbuild $BUILDARG
OUT="$A/out"; mkdir -p "$OUT"; R="$A/run-replace-$BUILD-$HTTP${OUTTAG:-}"; rm -rf "$R"; mkdir -p "$R"
exec > >(tee "$OUT/replace-$BUILD-$HTTP${OUTTAG:-}.out") 2>&1
trap 'down' EXIT
epoch() { date -d "$1" +%s.%N; }
echo "### build=$BUILD ($HBIN) http=$HTTP observe=${OBS}s   $(date -u +%FT%TZ)"
down; pg_up; policy; harness_start || exit 1
HARNESS_NETNS_OWNER=$PG; cli_up $PG
echo "authority=$AUTH vpc=$VPC"
sup_start $SUP --http $HTTP
wait_log $SUP '^SUP R' 30 || { echo "FAIL helper 1 never ready"; exit 1; }
sleep 2
echo "baseline through helper 1: $(tpsql 6432 '' -At -c "select 'ok from '||inet_client_addr()")"
pg_direct -c "create unlogged table addr_copy(t text)" >/dev/null
CP="$(conn 6432 "")"; ROW=$(head -c 2000 /dev/zero | tr "\0" x)
PSQL=(podman exec -i -e PGPASSWORD $CLI timeout -s KILL $((OBS+30)) psql -X -At)
# client 1: idle in a query (no unacked data), client 2: trickling COPY IN (always has unacked data in flight)
ctl peer-opts ${PEEROPTS:-ka=0 uto=0} >/dev/null
: > "$R/events.log"
( "${PSQL[@]}" "$CP" -c "select pg_sleep(1000)" >"$R/c1.out" 2>"$R/c1.err"; echo "$(now) client-idle exit=$?" >> "$R/events.log" ) &
( (echo "copy addr_copy from stdin;"; while :; do echo "$ROW"; sleep 0.2; done) | "${PSQL[@]}" "$CP" >/dev/null 2>"$R/c2.err"; echo "$(now) client-copyin exit=$?" >> "$R/events.log" ) &
sleep 4
echo "helper 1 sessions open: $(pktview $SUP | tail -1 | grep -o 'open=[0-9]*')"
echo "provider before: $(ctl requests)"
echo ">>> starting helper 2 with the same credential"
sup_start $SUP2 --http $HTTP
T0=$(epoch "$(podman logs -t $SUP2 2>&1 | head -1 | cut -d' ' -f1)")
echo "helper 2 container first log line = T0 $(date -u -d @$T0 +%T.%N | cut -c1-12)"
# probe every second through the tunnel for the observation period
( end=$(( $(date +%s) + OBS )); while [ $(date +%s) -lt $end ]; do
    out=$(podman exec -e PGPASSWORD $PG timeout 8 psql -X -qAt "$(conn 6432 "connect_timeout=5")" -c "select 'ok '||inet_client_addr()" 2>&1 | head -1)
    echo "$(now) $out"; sleep 1; done ) > "$R/probe.log" 2>&1 &
PROBE=$!
if [ -n "${DUMP:-}" ]; then sleep 20; echo ">>> DUMP: SIGQUIT to helper 1 (goroutine dump), T+$(rel $(now) $T0)"; podman exec $SUP sh -c 'kill -QUIT $(pidof pg-connect-helper)' ; sleep 2; podman logs $SUP 2>&1 | sed -n '/^SIGQUIT/,$p' > "$R/goroutines.txt"; echo "goroutine dump: $(wc -l < $R/goroutines.txt) lines -> $R/goroutines.txt"; sleep $((OBS-22)); else sleep $OBS; fi; wait $PROBE 2>/dev/null; sleep 1
for c in $SUP $SUP2; do
  echo; echo "--- $c log (s after helper 2 started; quic-go noise and 1 s stats removed):"
  suplog $c | grep -v 'SUP PKT\|receive buffer\|UDP buffer' | while read -r ts rest; do e=$(epoch "$ts"); printf '  %+7.2f  %s\n' "$(awk -v a=$e -v b=$T0 'BEGIN{print a-b}')" "$(echo "$rest" | sed 's/^time=[^ ]* //' | cut -c1-200)"; done | awk '$1+0>-6' | head -${LOGLINES:-40}
  echo "  last status: $(pktview $c | tail -1)"
done
echo; echo "--- client views (s after helper 2 started):"
while read -r t what; do printf '  %+7.2f  %s\n' "$(awk -v a=$t -v b=$T0 'BEGIN{print a-b}')" "$what"; done < "$R/events.log"
echo "  idle-query client stderr: $(head -c 200 $R/c1.err | tr '\n' ' ')"; echo "  copy-in client stderr:   $(head -c 200 $R/c2.err | tr '\n' ' ')"
echo "--- probe (1 query/s through the tunnel): ok=$(grep -c ' ok ' $R/probe.log) fail=$(grep -vc ' ok ' $R/probe.log)"
grep -v ' ok ' "$R/probe.log" | head -5 | while read -r t rest; do printf '  fail %+7.2f  %s\n' "$(awk -v a=$t -v b=$T0 'BEGIN{print a-b}')" "$(echo "$rest" | cut -c1-120)"; done
echo "--- modelled client TCP endings (harness log, s after helper 2 started):"
podman logs -t $HARNESS 2>&1 | grep 'bridge copy ended' | while read -r ts rest; do e=$(epoch "$ts"); awk -v e="$e" -v t="$T0" 'BEGIN{exit !(e>t-1)}' && printf '  %+7.2f  %s\n' "$(awk -v a=$e -v b=$T0 'BEGIN{print a-b}')" "$(echo "$rest" | grep -o 'after=[^ ]* err=.*' | cut -c1-110)"; done
echo "--- SUP EXIT lines: h1=[$(suplog $SUP | grep -o 'SUP EXIT code=[0-9-]*')] h2=[$(suplog $SUP2 | grep -o 'SUP EXIT code=[0-9-]*')]"
echo "--- provider: $(ctl requests)"
echo "--- 'tunnel up' events per helper: h1=$(suplog $SUP | grep -c 'msg="tunnel up"') h2=$(suplog $SUP2 | grep -c 'msg="tunnel up"')"
