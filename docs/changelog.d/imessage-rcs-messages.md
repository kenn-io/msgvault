### Bug fixes

- `import-imessage` now stores RCS messages as RCS instead of iMessage. To correct messages you already imported, rerun it without `--after`, `--before`, or `--limit`, keeping your original `--db-path` and `--me` options if you used them.
