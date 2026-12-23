### Bug fixes

- Start a new log file each day, and when the current one is full, while the
  daemon keeps running. Before, this happened only when msgvault started, so one
  long run wrote a single file without a limit.
- Limit the length of the request path and request ID in log lines.
