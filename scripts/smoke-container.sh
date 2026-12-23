#!/usr/bin/env bash
set -euo pipefail

image="${1:?Usage: scripts/smoke-container.sh IMAGE}"
script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

docker run --rm --network none "$image" version
docker run --rm --network none "$image" --help

containers=()
tools="$(mktemp -d)"
cleanup() {
  [ "${#containers[@]}" -eq 0 ] || docker rm -f -v "${containers[@]}" >/dev/null
  rm -rf "$tools"
}
trap cleanup EXIT

# Docker runs the image's own health check against the default command.
server="$(docker run -d --network none --health-interval 1s "$image")"
containers+=("$server")
health=starting
for _ in $(seq 30); do
  health="$(docker inspect --format '{{.State.Health.Status}}' "$server")"
  [ "$health" != healthy ] || break
  sleep 1
done
if [ "$health" != healthy ]; then
  echo "container health is $health" >&2
  docker logs "$server" >&2
  exit 1
fi

# The image has no shell, so mount the Busybox that the Dockerfile pins.
tools_image="$(sed -n 's/^FROM \(.*\) AS smoke-tools$/\1/p' "$script_dir/../Dockerfile")"
tools_container="$(docker create "$tools_image")"
containers+=("$tools_container")
docker cp "$tools_container:/bin/." "$tools"
chmod 0755 "$tools"

docker run --rm --network none -i \
  --mount "type=bind,src=$tools,dst=/tmp/smoke,readonly" \
  --env PATH=/tmp/smoke:/usr/local/bin \
  --entrypoint /tmp/smoke/sh "$image" -s \
  < "$script_dir/smoke-image.sh"
