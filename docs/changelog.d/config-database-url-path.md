### Bug fixes

- A SQLite path in `[data].database_url` now expands `~` and resolves a relative path against the config directory, so every command opens the same archive from any working directory. If you already use such a path, move the existing database to the new location or set its absolute path.
