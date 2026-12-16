#!/bin/sh
# PGXS installcheck against a running server, twice: preloaded (shared memory present)
# and not preloaded (functions must be inert, same expected output). Runs inside the test container.
set -eu
major=$1; out=$2
bin=/usr/lib/postgresql/$major/bin
cp -r /repo/Makefile /repo/pg_connect.control /repo/src /repo/sql /repo/test /tmp/ic 2>/dev/null || { mkdir -p /tmp/ic && cp -r /repo/Makefile /repo/pg_connect.control /repo/src /repo/sql /repo/test /tmp/ic/; }
chown -R postgres:postgres /tmp/ic
for mode in preload nopreload; do
    d=/tmp/ic-$mode; rm -rf $d; mkdir $d; chown postgres:postgres $d
    runuser -u postgres -- $bin/initdb -D $d/data -A trust --no-locale -E UTF8 >/dev/null
    {
        echo "listen_addresses = ''"; echo "unix_socket_directories = '$d'"
        [ $mode = preload ] && { echo "shared_preload_libraries = 'pg_connect'"; echo "pg_connect.enabled = off"; }
    } >> $d/data/postgresql.conf
    runuser -u postgres -- $bin/pg_ctl -D $d/data -l $d/log -w start >/dev/null
    rm -rf /tmp/ic/results /tmp/ic/regression.diffs /tmp/ic/regression.out
    rc=0
    (cd /tmp/ic && runuser -u postgres -- make -j1 with_llvm=no installcheck PGHOST=$d PGUSER=postgres) > $out/installcheck-$mode.log 2>&1 || rc=$?
    cat $out/installcheck-$mode.log
    [ -f /tmp/ic/regression.diffs ] && cp /tmp/ic/regression.diffs $out/installcheck-$mode.diffs
    runuser -u postgres -- $bin/pg_ctl -D $d/data -m fast -w stop >/dev/null
    [ $rc -eq 0 ] || { echo "installcheck ($mode) FAILED"; exit 1; }
    echo "installcheck ($mode) passed"
done
