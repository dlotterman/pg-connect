#!/bin/bash
# Builds the address-change / replacement test harness into helper/work/addr/bin (offline, via gocmd.sh):
#   pgc-addr-harness   patched masquetest (go.harness.mod; run ./fetch-deps.sh first)
# It does NOT touch cmd/, internal/ or bin/. The helper binaries under test are copied (snapshotted) from bin/
# so that another agent rebuilding bin/ does not change what is being tested.
set -euo pipefail
cd "$(dirname "$0")/.."
export OFFLINE=${OFFLINE:-1}
A=work/addr; mkdir -p $A/bin
scripts/gocmd.sh sh -c '
set -e
gofmt -l test/addr-harness | tee /dev/stderr | (! grep .)
go build -modfile=go.harness.mod -trimpath -tags harness -o work/addr/bin/pgc-addr-harness ./test/addr-harness
'
# snapshot of the binaries under test
for b in pg-connect-helper pgc-harness blockhup; do cp bin/$b $A/bin/$b; done
( cd $A/bin && sha256sum $(ls | grep -v SHA256SUMS) | tee SHA256SUMS )
