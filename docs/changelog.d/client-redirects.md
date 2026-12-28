### Bug fixes

- msgvault no longer resends your API key when a server redirects a request, for example to a proxy's sign-in page. The error names the address the server points to, so you can correct `[remote] url`. Google and MCP sign-in requests also stop at a redirect.
- `export-token --to` no longer sends the configured remote's key to a different server. Pass that server's key with `--api-key` or `MSGVAULT_REMOTE_API_KEY`, and `--allow-insecure` if it uses HTTP.
