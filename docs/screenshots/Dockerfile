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

# Stage 2: Screenshot runtime with freeze + tmux
FROM debian:bookworm-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
    bash \
    tmux \
    fontconfig \
    ca-certificates \
    curl \
    && rm -rf /var/lib/apt/lists/*

# Install fonts for screenshot rendering (mobile-compatible fallback chain)
# On rootless Docker with fuse-overlayfs, the first fc-cache cannot replace the
# cache from the previous step. The second run succeeds.
RUN apt-get update && apt-get install -y --no-install-recommends \
    fonts-liberation \
    && rm -rf /var/lib/apt/lists/* && \
    { fc-cache -f || fc-cache -f; }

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

WORKDIR /tapes
USER 1000:1000
ENTRYPOINT ["bash"]
