#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
IMAGE_NAME="msgvault-vhs"
DEMO_DATA_DIR="$SCRIPT_DIR/demo-data"
OUTPUT_DIR="$SCRIPT_DIR/../assets/generated"

usage() {
    cat <<EOF
Usage: $(basename "$0") [OPTIONS]

Generate msgvault SVG screenshots using freeze + tmux.

Options:
  --repo PATH     Path to msgvault source repo (default: integrated repo root)
  --skip-data     Skip demo data generation
  --skip-build    Skip Docker image build
  -h, --help      Show this help
EOF
}

REPO="${MSGVAULT_REPO:-$SCRIPT_DIR/../..}"
SKIP_DATA=false
SKIP_BUILD=false

while [[ $# -gt 0 ]]; do
    case "$1" in
        --repo)       REPO="$2"; shift 2 ;;
        --skip-data)  SKIP_DATA=true; shift ;;
        --skip-build) SKIP_BUILD=true; shift ;;
        -h|--help)    usage; exit 0 ;;
        *)            echo "Unknown option: $1"; usage; exit 1 ;;
    esac
done

REPO_RESOLVED="$(cd "$REPO" 2>/dev/null && pwd)" || {
    echo "Error: msgvault repo not found at $REPO"
    echo "Pass --repo PATH or set MSGVAULT_REPO."
    exit 1
}
REPO="$REPO_RESOLVED"
export MSGVAULT_REPO="$REPO"
# Use a fixed default version ("dev", omitted from the TUI title bar) so
# generated SVGs do not churn across release tags or shallow vs. full clones.
SCREENSHOT_VERSION="${MSGVAULT_DOCS_SCREENSHOT_VERSION:-dev}"
# Containers run as the caller so every generated file stays removable without root.
# In a rootless Docker container, the caller is root.
DOCKER_USER="$(id -u):$(id -g)"
case "$(docker info --format '{{.SecurityOptions}}')" in
*name=rootless*) DOCKER_USER=0:0 ;;
esac
# Trixie ships SQLite 3.46+, needed for OCTET_LENGTH in internal/store/schema.sql.
UV_IMAGE="ghcr.io/astral-sh/uv:0.9.5-python3.12-trixie-slim"

# --- Step 1: Generate demo data ---
if [[ "$SKIP_DATA" == false ]]; then
    echo "==> Generating demo data..."
    docker run --rm --user "$DOCKER_USER" \
        -e HOME=/tmp -e UV_CACHE_DIR=/tmp/uv-cache \
        -e TZ=UTC -e LC_ALL=C.UTF-8 \
        -e MSGVAULT_REPO=/repo \
        -v "$REPO:/repo:ro" \
        -v "$SCRIPT_DIR:/work" -w /work \
        "$UV_IMAGE" uv run generate_demo_data.py
    echo ""
fi

# --- Step 2: Build Docker image ---
if [[ "$SKIP_BUILD" == false ]]; then
    echo "==> Building Docker image: $IMAGE_NAME"
    DOCKER_BUILDKIT=1 docker build \
        --build-arg "MSGVAULT_VERSION=$SCREENSHOT_VERSION" \
        -t "$IMAGE_NAME" -f "$SCRIPT_DIR/Dockerfile" "$REPO"
    echo ""
fi

# --- Step 3: Bring the demo schema and search index current, then build the analytics cache ---
echo "==> Building analytics cache..."
# repair derived finishes work the daemon would otherwise do in the background
# during the captures, changing the database size that the stats image shows.
docker run --rm --user "$DOCKER_USER" -e HOME=/tmp \
    -e TZ=UTC -e LC_ALL=C.UTF-8 \
    -v "$DEMO_DATA_DIR:/data" \
    -e "MSGVAULT_HOME=/data" \
    --entrypoint bash \
    "$IMAGE_NAME" \
    -c 'trap "msgvault --local daemon stop >/dev/null" EXIT; msgvault --local database init >/dev/null && msgvault --local fts rebuild >/dev/null && msgvault --local repair derived >/dev/null && msgvault --local cache build --full-rebuild'
# Compact the database: page splits, and so its size, vary with write batching.
docker run --rm --network none --user "$DOCKER_USER" \
    -v "$DEMO_DATA_DIR:/data" \
    "$UV_IMAGE" python3 -c 'import sqlite3; sqlite3.connect("/data/msgvault.db").execute("VACUUM")'
echo ""

# --- Step 4: Generate screenshots ---
mkdir -p "$OUTPUT_DIR"

echo "==> Generating SVG screenshots..."
# No network: the TUI's update check would otherwise put a release banner in every image.
docker run --rm --network none --user "$DOCKER_USER" -e HOME=/tmp \
    -e TZ=UTC -e LC_ALL=C.UTF-8 \
    -v "$SCRIPT_DIR:/tapes" \
    -v "$DEMO_DATA_DIR:/data" \
    -v "$OUTPUT_DIR:/output" \
    -e "MSGVAULT_HOME=/data" \
    "$IMAGE_NAME" \
    /tapes/generate-screenshots.sh /output

echo ""
echo "Done! Output files are in $OUTPUT_DIR"
