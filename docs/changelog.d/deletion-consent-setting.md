### Improvements

- Allow remote deletion from Settings → Advanced in the Web UI. The switch writes `[deletion] remote_enabled` to the daemon's `config.toml`, so `msgvault delete-staged` on that host can run without editing the file by hand.
