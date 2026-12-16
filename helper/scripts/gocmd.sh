#!/bin/bash
# Run a go command in the pinned Go container. Module/build caches live in
# ./.cache (gitignored). Set OFFLINE=1 to use --network=none (and GOPROXY=off).
# The container gets the project's proxy variables from podman's defaults;
# nothing here sets or changes proxies.
set -euo pipefail
here="$(cd "$(dirname "$0")/.." && pwd)"
mkdir -p "$here/.cache/gomod" "$here/.cache/gobuild" "$here/bin" "$here/../test/contract"
net=()
envs=()
if [ "${OFFLINE:-0}" = 1 ]; then net=(--network=none); envs=(-e GOPROXY=off -e GOFLAGS=-mod=mod); fi
exec podman run --rm --name "pgc-helper-go-$$" "${net[@]}" "${envs[@]}" \
  -e GOMODCACHE=/cache/gomod -e GOCACHE=/cache/gobuild -e CGO_ENABLED=${CGO:-0} -e GOTOOLCHAIN=local ${GOEXTRA:+$GOEXTRA} \
  -v "$here:/work" -v "$here/.cache:/cache" -v "$here/../test/contract:/contract" -e PGC_CONTRACT_DIR=/contract -w /work \
  docker.io/library/golang:1.27-bookworm "$@"
