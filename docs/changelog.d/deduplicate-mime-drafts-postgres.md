### Bug fixes

- `msgvault deduplicate --content-hash` now hashes only email MIME payloads (`raw_format = 'mime'`), so non-MIME archives such as Google Voice HTML exchanges are no longer collapsed as duplicates.
- `msgvault deduplicate` now marks unsent drafts as `[draft]` in reports and never picks a draft over a non-draft copy (including file-imported Maildir, mbox, PST, and EMLX archives).
- `msgvault deduplicate` now resolves the SQLite database path only when creating a backup, allowing `--dry-run`, `--no-backup`, and `--undo` to run on PostgreSQL archives.
