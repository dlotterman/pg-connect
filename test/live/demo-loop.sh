#!/bin/sh
# Runs inside the Compute instance (postgres:18-alpine). Every 10 s: collect addresses and DNS answers,
# then insert one row into demo_report over the Connect tunnel (verify-full against db.demo).
# Never exits. Failures are carried in the next row's note.
DB=${DB_ADDR:?}
CONN="sslmode=verify-full sslrootcert=/ca/ca.crt user=demo dbname=postgres connect_timeout=10"
ERR=""
H=$(hostname)
ins() { # hostaddr note
  psql -X -q -v ON_ERROR_STOP=1 -v h="$H" -v a="$ADDRS" -v d="$DNS" -v n="$2" "host=db.demo hostaddr=$1 $CONN" <<'SQL' 2>&1
insert into demo_report(hostname, addrs, dns, note) values (:'h', :'a', :'d', :'n');
SQL
}
lookup() { # name -> "name=<answers>" (AAAA)
  out=$(nslookup -type=AAAA "$1" 2>&1 | tr '\n' ' ' | sed 's/  */ /g')
  echo "$1=[$out]"
}
while :; do
  ADDRS="$(ip -6 -o addr show 2>/dev/null | awk '{print $2" "$4}' | tr '\n' ';') route=$(ip -6 route get $DB 2>&1 | head -1)"
  DNS="resolv=$(grep nameserver /etc/resolv.conf | tr '\n' ' ')"
  for n in "$H.instances.datum.internal" pgc-live-demo-db.datum.internal pgc-live-demo-db.default.datum.internal pgc-live-demo-db.connectors.datum.internal; do
    DNS="$DNS $(lookup "$n")"
  done
  out=$(ins "$DB" "${ERR:+prev_err=$ERR}")
  if [ -n "$out" ]; then ERR=$(echo "$out" | head -c 200 | tr '\n' ' '); echo "insert failed: $ERR"; else ERR=""; echo "insert ok $(date -u +%T)"; fi
  # a DNS candidate for the database device that resolves to an fd address: second insert via that name
  for n in pgc-live-demo-db.datum.internal pgc-live-demo-db.default.datum.internal pgc-live-demo-db.connectors.datum.internal; do
    a=$(nslookup -type=AAAA "$n" 2>/dev/null | awk '/^Address/ && $NF ~ /^fd/ {print $NF; exit}')
    [ -n "$a" ] && ins "$a" "via-dns $n -> $a" >/dev/null 2>&1
  done
  sleep 10
done
