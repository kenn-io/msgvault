ARG DUCKDB=prebuilt

# Frontend build stage. Bun is present only here; the release image contains
# neither a JavaScript runtime nor a filesystem web distribution.
FROM oven/bun:1.4.4@sha256:1d22548f177f4ff38e0c15baa3c2c46c6c2060ba2d1bc573bb4720b407548f1d AS web-builder

WORKDIR /src
COPY web/package.json web/bun.lock ./web/
COPY web/patches ./web/patches
RUN cd web && bun install --frozen-lockfile
COPY api/openapi.yaml ./api/openapi.yaml
COPY web/ ./web/
RUN cd web && bun run generate && bun run build

# Go build stage.
# Pin by digest for reproducibility; update periodically.
FROM golang:1.27.5-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f AS duckdb-prebuilt

# Install build dependencies for CGO (SQLite, DuckDB).
# libsqlite3-dev provides sqlite3.h, required to compile the sqlite-vec
# extension (asg017/sqlite-vec-go-bindings) under -tags sqlite_vec.
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    gcc \
    g++ \
    make \
    git \
    libsqlite3-dev \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /src

# Fall back to the module's source repo on any proxy error, not just 404/410.
ENV GOPROXY=https://proxy.golang.org|direct

# Reuse bounded Go compiler/module caches across candidate builds. These
# mounts are build-only and do not become part of the runtime image.
ARG TARGETARCH
ARG GO_BUILD_PROCS=2
ENV GOMAXPROCS=${GO_BUILD_PROCS} GOGC=35 GOMEMLIMIT=6GiB GOFLAGS=-p=1
COPY go.mod go.sum ./
RUN --mount=type=cache,id=msgvault-mod-${TARGETARCH},target=/go/pkg/mod,sharing=locked go mod download

# The prebuilt AMD64 library needs x86-64-v3. For older CPUs, rebuild the
# same revision and extensions using the Go module's static extension loader.
FROM duckdb-prebuilt AS duckdb-portable
ARG DUCKDB_BUILD_JOBS=2
RUN test "$TARGETARCH" = amd64 && apt-get update && apt-get install -y --no-install-recommends cmake ninja-build
RUN --mount=type=cache,id=msgvault-mod-${TARGETARCH},target=/go/pkg/mod,sharing=locked <<'EOF'
set -eu
module=go.duckdb.org/libduckdb/linux-amd64
go mod download "$module"
lib=$(go list -m -f '{{.Dir}}' "$module")
version=$(sed -n 's/.*"duckdb_version": "\([^"]*\)".*/\1/p' "$lib/provenance.json")
commit=$(sed -n 's/.*"source": "\([^"]*\)".*/\1/p' "$lib/provenance.json")
git clone --depth 1 --branch "$version" https://github.com/duckdb/duckdb.git /duckdb
test "$(git -C /duckdb rev-parse HEAD)" = "$commit"
cmake -S /duckdb -B /build -G Ninja -DCMAKE_BUILD_TYPE=Release \
    -DDUCKDB_EXPLICIT_VERSION="$version" -DDUCKDB_OPTIMIZATION_PROFILE=NONE \
    -DBUILD_SHELL=OFF -DBUILD_UNITTESTS=OFF \
    -DBUILD_EXTENSIONS='parquet;json;icu;autocomplete;tpcds;tpch'
cd /build
cmake --build . --parallel "$DUCKDB_BUILD_JOBS" --target \
    duckdb_static duckdb_httplib duckdb_loadable_extensions core_functions_extension \
    parquet_extension json_extension icu_extension autocomplete_extension tpcds_extension tpch_extension
cc -O2 -c "$lib/static_extension_loader.c" -o loader.o
{
    echo 'CREATE libduckdb_bundle.a'
    echo 'ADDMOD loader.o'
    echo 'ADDLIB src/libduckdb_static.a'
    echo 'ADDLIB src/main/http/libduckdb_httplib.a'
    echo 'ADDLIB src/main/extension/libduckdb_loadable_extensions.a'
    find extension -name 'lib*_extension.a' -printf 'ADDLIB %p\n'
    echo SAVE
    echo END
} | ar -M
EOF
ENV DUCKDB_TAG=duckdb_use_static_lib \
    CGO_LDFLAGS="-L/build -lduckdb_bundle -lstdc++ -lm -ldl"

FROM duckdb-${DUCKDB} AS builder
# Copy source and build
COPY . .
# Never trust an ambient or host-staged frontend bundle. The pinned frontend
# stage is the sole source of release assets for this image build.
RUN find internal/web/dist -mindepth 1 -maxdepth 1 ! -name stub.html -exec rm -rf {} +
COPY --from=web-builder /src/web/dist/ ./internal/web/dist/

ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown

# Note: Module path must match go.mod (go.kenn.io/msgvault)
# posthog.projectKey is the public PostHog ingest key for anonymous telemetry;
# builds without it send no telemetry.
RUN --mount=type=cache,id=msgvault-mod-${TARGETARCH},target=/go/pkg/mod,sharing=locked \
    --mount=type=cache,id=msgvault-build-${TARGETARCH},target=/root/.cache/go-build,sharing=locked \
    CGO_ENABLED=0 go build -trimpath -buildvcs=false \
        -o /msgvault-codex-bridge ./cmd/msgvault-codex-bridge \
    && bridge_digest=$(sha256sum /msgvault-codex-bridge | cut -d' ' -f1) \
    && CGO_ENABLED=1 go build \
    -tags "fts5 sqlite_vec ${DUCKDB_TAG}" \
    -trimpath \
    -ldflags="-s -w \
        -X go.kenn.io/msgvault/cmd/msgvault/cmd.Version=${VERSION} \
        -X go.kenn.io/msgvault/cmd/msgvault/cmd.Commit=${COMMIT} \
        -X go.kenn.io/msgvault/cmd/msgvault/cmd.BuildDate=${BUILD_DATE} \
        -X go.kenn.io/kit/telemetry/posthog.projectKey=phc_AzHd9YvuHR7M5poKzC6eW654d3SgKyBdoQPuwkWhimUf \
        -X go.kenn.io/msgvault/internal/peoplesweep.codexBridgeSHA256=${bridge_digest}" \
    -o /msgvault \
    ./cmd/msgvault

# Runtime stage - Debian provides current glibc for CGO/DuckDB bindings
FROM debian:bookworm-slim@sha256:734a72b3d6142a71993b4bc580ca01d8ca687f77a2c422d96a961d3376b179bc

# Install runtime dependencies (libstdc++ required for CGO/DuckDB)
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get upgrade -y --no-install-recommends \
    && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    ca-certificates \
    tzdata \
    wget \
    libstdc++6 \
    libpcre2-8-0 \
    bubblewrap \
    && rm -rf /var/lib/apt/lists/*

# Create non-root user
RUN groupadd --gid 1000 msgvault \
    && useradd --uid 1000 --gid msgvault --home-dir /home/msgvault --create-home --shell /bin/sh msgvault

# Copy binary from builder
COPY --from=builder /msgvault /usr/local/bin/msgvault
COPY --from=builder --chown=msgvault:msgvault /msgvault-codex-bridge /usr/local/bin/msgvault-codex-bridge

# Set up data directory with correct ownership
ENV MSGVAULT_HOME=/data
RUN mkdir -p /data && chown msgvault:msgvault /data
VOLUME /data

# Switch to non-root user
USER msgvault
WORKDIR /data

# Exercise this runtime before exporting it, without shipping smoke data/scripts.
RUN --network=none --mount=type=bind,source=scripts/smoke-image.sh,target=/tmp/smoke-image.sh \
    sh /tmp/smoke-image.sh

# Health check using wget (curl not included to keep image small)
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD wget -qO/dev/null http://localhost:8080/health || exit 1

# Default port for HTTP API
EXPOSE 8080

# Use entrypoint so users can run any msgvault command
ENTRYPOINT ["msgvault"]

# Default to serve mode
CMD ["serve"]
