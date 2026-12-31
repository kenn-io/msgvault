#!/usr/bin/env bash
# Build every file on the docs-generated-assets branch into docs/assets/generated
# and, when OUTPUT_DIR is given, OUTPUT_DIR/assets. The host needs only Bash and
# Docker, so automated screenshot runners can call this through
# `make docs-screenshots` with DOCS_SCREENSHOTS_OUTPUT set.
set -euo pipefail

output="${1:-}"
script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
docs_root="$(cd "$script_dir/.." && pwd)"
generated="$docs_root/assets/generated"

# Run as the caller so every generated file stays removable without root.
# In a rootless Docker container, the caller is root.
container_user="$(id -u):$(id -g)"
case "$(docker info --format '{{.SecurityOptions}}')" in
*name=rootless*) container_user=0:0 ;;
esac

bash "$script_dir/build-images.sh"

# Keep the mounted directory inside the checkout. A runner's Docker daemon may
# not see the runner's private /tmp, and then mounts an empty directory instead.
rendered="$(mktemp -d "$script_dir/rendered.XXXXXX")"
trap 'rm -rf "$rendered"' EXIT
for image in tui diagrams web; do
    echo "==> Rendering $image..."
    # No network: every input is in the image, so the result cannot depend on
    # what a server returns. The TUI's update check would otherwise put a release
    # banner in every image.
    docker run --rm --network none --user "$container_user" \
        -v "$rendered:/output" "docs-screenshots/msgvault-$image"
done

# The publisher pushes these files to a public branch. Accept only regular
# files, so a link a container left behind cannot pull in a host file.
unexpected="$(find "$rendered" ! -type d ! -type f)"
if [[ -n "$unexpected" ]]; then
    printf 'Rendered output is not a regular file: %s\n' "$unexpected" >&2
    exit 1
fi

while IFS= read -r -d '' image; do
    if [[ "$(head -c 8 "$image" | od -An -tx1 | tr -d ' \n')" != 89504e470d0a1a0a ]]; then
        printf 'Rendered output is not a PNG file: %s\n' "$image" >&2
        exit 1
    fi
done < <(find "$rendered" -type f -name '*.png' -print0)

rm -rf "$generated"
mkdir -p "$generated"
cp -R "$rendered/." "$generated/"
if [[ -n "$output" ]]; then
    mkdir -p "$output/assets"
    cp -R "$rendered/." "$output/assets/"
    echo "Wrote $(find "$output/assets" -type f | wc -l) files to $output/assets"
fi
