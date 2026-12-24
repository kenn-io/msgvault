### Bug fixes

- `msgvault mcp --http` no longer serves the archive with an old API key after you
  replace the daemon's key. It now stops with a message, and you can start it
  again with the new key. A server with its own `--http-token-file` or
  `--http-token-env` keeps running.
