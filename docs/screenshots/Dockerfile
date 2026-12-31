# syntax=docker/dockerfile:1.28
# Stage 1: Build msgvault binary
FROM golang:1.27.5-bookworm AS builder

ARG MSGVAULT_VERSION=dev

RUN apt-get update && apt-get install -y --no-install-recommends git make gcc g++ libsqlite3-dev && rm -rf /var/lib/apt/lists/*

COPY . /src
WORKDIR /src
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=1 go build -buildvcs=false -tags "fts5 sqlite_vec" \
      -ldflags="-X go.kenn.io/msgvault/cmd/msgvault/cmd.Version=${MSGVAULT_VERSION}" \
      -o msgvault ./cmd/msgvault

# Stage 2: Generate the demo database
# Trixie ships SQLite 3.46+, needed for OCTET_LENGTH in internal/store/schema.sql.
FROM ghcr.io/astral-sh/uv:0.9.5-python3.12-trixie-slim AS demo-data

ENV TZ=UTC LC_ALL=C.UTF-8
COPY internal/store/schema.sql /repo/internal/store/schema.sql
COPY docs/screenshots/generate_demo_data.py /repo/docs/screenshots/
RUN uv run /repo/docs/screenshots/generate_demo_data.py

# Stage 3: Screenshot runtime with freeze + tmux
FROM debian:bookworm-slim

# fonts-liberation renders the screenshots (mobile-compatible fallback chain).
# Install it with fontconfig: on rootless Docker with fuse-overlayfs, a later
# step cannot replace the font cache that this one writes.
RUN apt-get update && apt-get install -y --no-install-recommends \
    bash \
    tmux \
    fontconfig \
    fonts-liberation \
    ca-certificates \
    curl \
    && rm -rf /var/lib/apt/lists/* && \
    fc-cache -f

# Install freeze (arch-aware)
RUN FREEZE_VERSION="0.2.2" && \
    DPKG_ARCH="$(dpkg --print-architecture)" && \
    case "${DPKG_ARCH}" in \
      arm64) FREEZE_ARCH="arm64" ;; \
      *)     FREEZE_ARCH="x86_64" ;; \
    esac && \
    curl -fsSL "https://github.com/charmbracelet/freeze/releases/download/v${FREEZE_VERSION}/freeze_${FREEZE_VERSION}_Linux_${FREEZE_ARCH}.tar.gz" \
      | tar -xz -C /tmp && \
    mv /tmp/freeze_*/freeze /usr/local/bin/freeze && \
    rm -rf /tmp/freeze_* && \
    freeze --version

# Copy msgvault binary from builder
COPY --from=builder /src/msgvault /usr/local/bin/msgvault

# Verify binary runs
RUN msgvault version

# The caller chooses the container user, so any user can update the database.
COPY --from=demo-data /repo/docs/screenshots/demo-data /data
RUN chmod -R a+rwX /data

COPY docs/screenshots/freeze.json docs/screenshots/generate-screenshots.sh /tapes/

ENV HOME=/tmp TZ=UTC LC_ALL=C.UTF-8 MSGVAULT_HOME=/data
WORKDIR /tapes
USER 1000:1000
CMD ["bash", "/tapes/generate-screenshots.sh", "/output"]
