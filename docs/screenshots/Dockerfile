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

# Stage 2: Screenshot tools from mise.lock
FROM golang:1.27.5-bookworm AS tools
COPY --from=jdxcode/mise:2026.12.16 /usr/local/bin/mise /usr/local/bin/mise
WORKDIR /tools
COPY docs/screenshots/mise.toml docs/screenshots/mise.lock ./
RUN mise trust && mise install && cp "$(mise which freeze)" /usr/local/bin/freeze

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
    && rm -rf /var/lib/apt/lists/* && \
    fc-cache -f

COPY --from=tools /usr/local/bin/freeze /usr/local/bin/freeze
RUN freeze --version

# Copy msgvault binary from builder
COPY --from=builder /src/msgvault /usr/local/bin/msgvault

# Verify binary runs
RUN msgvault version

WORKDIR /tapes
USER 1000:1000
ENTRYPOINT ["bash"]
