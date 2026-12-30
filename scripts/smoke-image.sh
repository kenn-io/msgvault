#!/bin/sh
# Runs inside the built image, both during Docker builds and after loading it.
# The image has no shell or core utilities, so the caller mounts Busybox.
set -eu

scratch="$(mktemp -d)"
export MSGVAULT_HOME="$scratch"
cleanup() {
  status=$?
  trap - EXIT
  msgvault daemon stop || status=1
  rm -rf "$scratch"
  exit "$status"
}
trap cleanup EXIT

# Exercise environment-only startup and persisted authentication in the stock
# runtime before installing the separate archive-query fixture below.
export MSGVAULT_BIND_ADDR=0.0.0.0 MSGVAULT_API_PORT=8080
msgvault daemon start
test ! -e "$scratch/config.toml"
test -s "$scratch/tokens/server-api-key"
cp "$scratch/tokens/server-api-key" "$scratch/first-server-key"
wget -q -O /dev/null http://127.0.0.1:8080/health
msgvault daemon status --check
msgvault daemon stop
if msgvault daemon status --check; then
  echo 'status --check passed without a daemon' >&2
  exit 1
fi
msgvault daemon start
cmp "$scratch/first-server-key" "$scratch/tokens/server-api-key"
test ! -e "$scratch/config.toml"
msgvault daemon stop
unset MSGVAULT_BIND_ADDR MSGVAULT_API_PORT

# The following loopback daemon reuses the key minted above. CLI clients read
# that key from tokens/ when they connect to the daemon.
cat > "$scratch/config.toml" <<'EOF'
[server]
api_port = 8080
bind_addr = "127.0.0.1"

[analytics]
auto_build_cache = false

[vector]
enabled = false
EOF

msgvault version
msgvault --help > /dev/null
msgvault init-db
test -s "$scratch/msgvault.db"
msgvault build-cache --full-rebuild
test "$(msgvault query --format csv 'SELECT COUNT(*) AS messages FROM messages')" = "$(printf 'messages\n0')"

wget -q -O /dev/null http://127.0.0.1:8080/health
wget -q -O "$scratch/index.html" http://127.0.0.1:8080/
asset="$(sed -n 's/.*<script type="module"[^>]* src="\(\/assets\/[^" ]*\.js\)".*/\1/p' "$scratch/index.html")"
test -n "$asset"
wget -q -O "$scratch/asset.js" "http://127.0.0.1:8080$asset"
test -s "$scratch/asset.js"

# The dynamic loader finds every library that Bubblewrap needs.
/usr/bin/bwrap --version

# Runtime is binary-only: no shell, package manager, frontend toolchain, or
# external asset tree.
test ! -e /bin/sh
test ! -e /usr/bin/apt-get
test ! -e /usr/local/bin/bun
test ! -e /usr/local/bin/node
test ! -d /usr/share/msgvault/web
