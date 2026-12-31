# syntax=docker/dockerfile:1.28
# Captures the Web UI documentation screenshots. build-images.sh passes the
# @playwright/test version from web/package.json, so the image's Chromium
# matches it. Go and Bun come from their official images at the versions go.mod
# and package.json pin.
ARG PLAYWRIGHT_VERSION
FROM golang:1.27.5-bookworm AS go
FROM oven/bun:1.4.4 AS bun

FROM mcr.microsoft.com/playwright:v${PLAYWRIGHT_VERSION}-noble AS runtime
RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    curl \
    perl \
    python3 \
    && rm -rf /var/lib/apt/lists/*
COPY --from=bun /usr/local/bin/bun /usr/local/bin/bun
RUN ln -s /usr/local/bin/bun /usr/local/bin/bunx
ENV TZ=UTC LC_ALL=C.UTF-8 PLAYWRIGHT_BROWSERS_PATH=/ms-playwright

FROM runtime AS build
RUN apt-get update && apt-get install -y --no-install-recommends \
    g++ \
    gcc \
    git \
    libsqlite3-dev \
    make \
    && rm -rf /var/lib/apt/lists/*
COPY --from=go /usr/local/go /usr/local/go
ENV PATH=/usr/local/go/bin:$PATH
COPY . /src
WORKDIR /src
RUN bash docs/fixtures/hydrate-fixture.sh --output-dir /fixture
RUN --mount=type=cache,target=/root/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    make docs-web-capture-binary DOCS_WEB_CAPTURE_BINARY=/msgvault

FROM runtime
COPY --from=build /msgvault /usr/local/bin/msgvault
COPY --from=build /fixture /fixture
COPY --from=build /src/docs /src/docs
COPY --from=build /src/web /src/web
# Playwright writes its test-results directory next to its config file.
RUN chmod a+rwx /src/docs/screenshots
ENV HOME=/tmp \
    MSGVAULT_DOCS_CAPTURE_BINARY=/usr/local/bin/msgvault \
    MSGVAULT_DOCS_FIXTURE_DIR=/fixture \
    MSGVAULT_DOCS_SCREENSHOT_OUTPUT_DIR=/output/web
WORKDIR /src
# pwuser in the Playwright image
USER 1001:1001
CMD ["bash", "docs/screenshots/generate-web-fixture-screenshots.sh"]
