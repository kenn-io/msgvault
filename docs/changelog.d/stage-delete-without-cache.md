### Bug fixes

- `msgvault stage-delete <query>` now works on PostgreSQL archives and on SQLite archives configured with `[analytics].engine = "sql"` by resolving matches through the live SQL search endpoints when no analytical cache is configured.
