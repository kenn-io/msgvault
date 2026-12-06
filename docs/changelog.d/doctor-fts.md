### New features

- Check stored full-text search documents against archived messages with [`msgvault doctor fts`](cli-reference.md#doctor-fts). The read-only check works on SQLite and PostgreSQL, supports paging with `--limit`, `--timeout`, and `--cursor`, and reports affected message IDs without printing message content.
