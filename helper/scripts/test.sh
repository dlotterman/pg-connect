#!/bin/bash
# Unit tests, vet and format check, offline in the Go container. The golden
# vector test reads/writes ../test/contract through the /contract mount
# (UPDATE_VECTOR=1 regenerates it: GOEXTRA="-e UPDATE_VECTOR=1" scripts/test.sh).
set -euo pipefail
cd "$(dirname "$0")/.."
export OFFLINE=1 CGO=1
scripts/gocmd.sh sh -c '
set -eu
# One command per line: set -e does not stop on a failing command inside an && list.
echo "== gofmt"
unformatted=$(gofmt -l cmd internal test)
if [ -n "$unformatted" ]; then echo "gofmt: not formatted:"; echo "$unformatted"; exit 1; fi
echo clean
echo "== go vet (default, harness, testhooks)"
go vet ./...
go vet -modfile=go.harness.mod -tags harness ./...
go vet -tags testhooks ./cmd/... ./internal/oauth ./internal/config ./test/fakeissuer ./test/oauthfake
echo ok
echo "== go test -race ./...   (public go.mod)"
go test -race -count=1 ./...
echo "== go test ./internal/sandbox   (no cgo, as the release: the sandbox needs AllThreadsSyscall)"
CGO_ENABLED=0 go test -count=1 -v -run TestSandbox ./internal/sandbox
echo "== go test -race -tags harness  (netstack SYN handler, dck1 verifier)"
go test -race -count=1 -modfile=go.harness.mod -tags harness ./internal/netstack ./internal/dck1
echo "== go test -race -tags testhooks  (OAuth verifier + socket server against the fake issuer; http allowed)"
go test -race -count=1 -tags testhooks ./internal/oauth ./internal/config
'
