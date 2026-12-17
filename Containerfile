# The official PostgreSQL image with pg-connect installed.
#
#   podman build -t pg-connect:18 .
#   docker build -f Containerfile -t pg-connect:18 .
#
# PG_MAJOR selects the PostgreSQL major version, 15 to 19 (default 18):
#
#   podman build --build-arg PG_MAJOR=17 -t pg-connect:17 .
#
# The image adds files only. It keeps the official image's entrypoint, user,
# volumes and environment variables, and the worker stays off until you enable it.
# See docs/container.md.
ARG PG_MAJOR=18
ARG GO_IMAGE=docker.io/library/golang:1.27-bookworm

# Build the helper as a static binary, and collect the licenses of what it links.
FROM ${GO_IMAGE} AS helper
WORKDIR /src/helper
COPY helper/go.mod helper/go.sum ./
RUN go mod download
COPY helper/ ./
RUN mkdir /out \
 && CGO_ENABLED=0 go build -trimpath -o /out/pg-connect-helper ./cmd/pg-connect-helper \
 && sh scripts/third-party-licenses.sh /out/pg-connect-helper /out/THIRD_PARTY_LICENSES

# Build the extension against the headers for the same PostgreSQL major version.
# The base image sets PG_MAJOR in its environment, so later stages can read it.
FROM docker.io/library/postgres:${PG_MAJOR} AS extension
RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      build-essential libkrb5-dev "postgresql-server-dev-$PG_MAJOR" \
 && rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY Makefile pg_connect.control ./
COPY sql/ sql/
COPY src/ src/
COPY --from=helper /out/pg-connect-helper /tmp/pg-connect-helper
RUN make with_llvm=no HELPER_BUILD=no HELPER=/tmp/pg-connect-helper DESTDIR=/out install

FROM docker.io/library/postgres:${PG_MAJOR}
LABEL org.opencontainers.image.title="pg-connect" \
      org.opencontainers.image.description="PostgreSQL with the pg-connect extension for Datum Connect" \
      org.opencontainers.image.source="https://github.com/dlotterman/pg-connect"
# The helper verifies the Connect gateway against the system CA certificates,
# which the base image does not include.
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates \
 && rm -rf /var/lib/apt/lists/*
COPY --from=extension /out/ /
COPY --from=helper /out/THIRD_PARTY_LICENSES /usr/share/doc/pg-connect/
COPY LICENSE /usr/share/doc/pg-connect/
