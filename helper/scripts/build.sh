#!/bin/bash
# Builds static binaries into ./bin (in the Go container, offline):
#   pg-connect-helper            production (public go.mod)
#   pg-connect-helper-testhooks  adds a SIGUSR1 "close my netstack" hook (test only)
#   pgc-harness                  test-only: patched masquetest + peer netstack + status-fd supervisor stand-in
#   oauthfake                    test-only: fake OIDC issuer, token minter and misbehaving socket stubs
# Test-only builds that use masquetest (tag harness) need ./fetch-deps.sh and go.harness.mod.
# Also checks that no test-only code is linked into the production binary.
set -euo pipefail
cd "$(dirname "$0")/.."
export OFFLINE=${OFFLINE:-1}
scripts/gocmd.sh sh -c '
set -e
gofmt -l cmd internal test | tee /dev/stderr | (! grep .)
go build -trimpath -o bin/pg-connect-helper ./cmd/pg-connect-helper
go build -trimpath -tags testhooks -o bin/pg-connect-helper-testhooks ./cmd/pg-connect-helper
go build -modfile=go.harness.mod -trimpath -tags harness -o bin/pgc-harness ./test/harness
go build -trimpath -tags testhooks -o bin/oauthfake ./test/oauthfake
gcc -O2 -Wall -o bin/blockhup test/blockhup.c
if go tool nm bin/pg-connect-helper | grep -E "fakeissuer|oauthfake|masquetest|dck1\.Verify|DialContextTCPFrom|installTestHooks.func|TESTHOOK" ; then
  echo "test-only code linked into bin/pg-connect-helper" >&2; exit 1
fi
echo "production binary: no masquetest / dck1.Verify / harness dial / testhook symbols"
'
ls -l bin
