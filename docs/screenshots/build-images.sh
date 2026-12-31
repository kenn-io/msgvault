#!/usr/bin/env bash
# Build the images that render the docs-generated-assets tree. Each one holds
# everything it needs, so rendering works without a network connection. The
# host needs only Bash and Docker.
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
docs_root="$(cd "$script_dir/.." && pwd)"
repo_root="$(cd "$docs_root/.." && pwd)"

echo "==> Building the TUI and CLI image..."
# Use a fixed default version ("dev", omitted from the TUI title bar) so
# generated SVGs do not churn across release tags or shallow vs. full clones.
docker build -t docs-screenshots/msgvault-tui \
    --build-arg "MSGVAULT_VERSION=${MSGVAULT_DOCS_SCREENSHOT_VERSION:-dev}" \
    -f "$script_dir/Dockerfile" "$repo_root"

echo "==> Building the concept diagram image..."
docker build -t docs-screenshots/msgvault-diagrams "$docs_root/diagrams"

echo "==> Building the Web UI image..."
# Use the Playwright image whose Chromium matches the pinned test package.
playwright_version="$(sed -n 's/.*"@playwright\/test": *"\([0-9][^"]*\)".*/\1/p' "$repo_root/web/package.json")"
[[ -n "$playwright_version" ]] || { echo "cannot read @playwright/test version from web/package.json" >&2; exit 1; }
docker build -t docs-screenshots/msgvault-web \
    --build-arg "PLAYWRIGHT_VERSION=$playwright_version" \
    -f "$script_dir/web-capture.Dockerfile" "$repo_root"
