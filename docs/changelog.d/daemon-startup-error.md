### Bug fixes

- When the background server fails to start, the command now shows the error,
  such as `address already in use`, instead of only the hint that followed it.
- `msgvault daemon status` now names the background server's log when no server
  is running.
