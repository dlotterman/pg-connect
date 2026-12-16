#!/bin/sh
# Build pg_connect with strict flags and run the supervisor tests on PostgreSQL majors, one
# rootless-Podman container per major (one after the other; MATRIX_PARALLEL=1 for parallel; each build uses one make job).
#   test/supervisor/run_matrix.sh [-o OUTDIR] [MAJOR...]      default majors: 15 16 17 18 19
# Optional: INSTALLCHECK=1 also runs the PGXS installcheck (PG18 only in the reported evidence).
# Containers are named pgc-sup-pg<N>-<pid> (concurrent runs don't collide); images localhost/pgc-sup-pg<N>
# are built on demand. Exits non-zero if any major fails, in serial and in parallel mode.
set -eu
repo=$(cd "$(dirname "$0")/../.." && pwd)
out=${TMPDIR:-/tmp}/pgc-sup-out
if [ "${1:-}" = "-o" ]; then out=$2; shift 2; fi
majors=${*:-15 16 17 18 19}
mkdir -p "$out"
one() {
    n=$1; name=pgc-sup-pg$n-$$; img=localhost/pgc-sup-pg$n; dir=$out/pg$n
    # 18+ needs libkrb5-dev for libpq/oauth.h (the pg_connect_oauth module): a separate image tag.
    if [ "$n" -ge 18 ]; then img=$img:oauth; fi
    mkdir -p "$dir"
    # Called from an || list and in the background, where set -e does not apply: check each step.
    if ! podman image exists "$img" && ! podman build -q --build-arg PGMAJOR="$n" -t "$img" \
        -f "$repo/test/supervisor/Containerfile" "$repo/test/supervisor" > "$dir/image-build.log" 2>&1; then
        echo 1 > "$dir/rc"; echo "PG$n rc=1 (image build failed, see $dir/image-build.log)"; return 1
    fi
    podman rm -f "$name" >/dev/null 2>&1 || true
    if ! podman run -d --name "$name" --network=none -v "$repo:/repo:ro" -v "$dir:/out:rw" "$img" \
        python3 /repo/test/supervisor/reaper.py >/dev/null; then
        echo 1 > "$dir/rc"; echo "PG$n rc=1 (container did not start)"; return 1
    fi
    rc=0
    podman exec -e ONLY="${ONLY:-}" -e INSTALLCHECK="${INSTALLCHECK:-}" "$name" sh -c '
        set -eu
        mkdir -p /build && cp -r /repo/Makefile /repo/pg_connect.control /repo/src /repo/sql /repo/test /build/
        cd /build
        pg_config --version
        make -j1 with_llvm=no > /out/build.log 2>&1 || { cat /out/build.log; exit 1; }
        grep -ci warning /out/build.log > /out/build-warnings.count || true
        make -j1 with_llvm=no install >> /out/build.log 2>&1
        gcc -O2 -Wall -Wextra -Werror -o /build/fake_helper test/supervisor/fake_helper.c
        python3 -I test/supervisor/run_tests.py --major '"$n"' --out /out ${ONLY:+--only $ONLY}
        if [ -n "${INSTALLCHECK:-}" ]; then sh test/supervisor/run_installcheck.sh '"$n"' /out; fi
    ' > "$dir/run.log" 2>&1 || rc=$?
    podman exec "$name" sh -c 'ps -eo pid,stat,comm | grep -E "Z|fake_helper|postgres" || true' > "$dir/leftover-processes.txt" 2>&1 || true
    podman rm -f -v "$name" >/dev/null 2>&1 || true
    echo "$rc" > "$dir/rc"
    echo "PG$n rc=$rc ($(tail -1 "$dir/run.log"))"
    return "$rc"
}
# One major at a time: five parallel containers filled this host's disk. MATRIX_PARALLEL=1 restores parallel runs.
fail=0
if [ -n "${MATRIX_PARALLEL:-}" ]; then
    pids=
    for n in $majors; do one "$n" & pids="$pids $!"; done
    for p in $pids; do wait "$p" || fail=1; done
else
    for n in $majors; do one "$n" || fail=1; done
fi
exit $fail
