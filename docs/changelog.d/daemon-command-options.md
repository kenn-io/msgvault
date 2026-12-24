### Bug fixes

- Commands run through the daemon can no longer replace its configuration, home
  directory, or log file. A request could pass options such as `--config`, and
  the last value won.
- `add-inline --cli-path` now needs proof that the request comes from the daemon's
  owner when no server API key is set. The `msgvault` command on the daemon host
  sends it for you.
