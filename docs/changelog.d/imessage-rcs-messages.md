### Bug fixes

- `import-imessage` now stores RCS messages as RCS instead of iMessage. To correct messages you already imported, rerun it without `--after`, `--before`, or `--limit`, keeping your original `--db-path` and `--me` options if you used them.
- If `message_types` under `[vector.embed.scope]` or `[vector.multimodal.scope]` lists `imessage` but not `rcs`, semantic or visual search no longer covers these messages. To keep them covered, add `"rcs"` to the list, then run `msgvault embeddings build --full-rebuild --yes` for semantic search or `msgvault multimodal build --yes` for visual search, and restart the daemon with `msgvault daemon restart`.
