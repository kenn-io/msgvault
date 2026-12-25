### Bug fixes

- When the background daemon fails to start, the command that started it now
  shows the error, such as `address already in use`. Before, it often showed
  only the hint printed after the error.
- When no daemon is running, `msgvault daemon status` now shows where to find
  the background daemon's log, if there is one.
