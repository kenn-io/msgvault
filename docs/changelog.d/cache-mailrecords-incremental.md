### Bug fixes

- Scheduled and post-import analytics cache builds no longer re-extract `message_records` from every mail body when attachments change or when staleness triggers a full Parquet rebuild. Committed `message_records` are kept for unchanged emails, and only new emails or messages with journaled body, attachment, message-fact, or conversation-title changes are re-scanned. Explicit `msgvault build-cache --full-rebuild` still re-extracts all email records from scratch.
- Analytics cache builds print progress before scanning `message_records` (and include that scan in `Total`), and log the reason whenever a full rebuild or full `message_records` re-extraction runs.
- `import-emlx`, `import-whatsapp`, and `import-imessage` now accept `--no-build-cache` so multi-account scripts can skip per-import refreshes and run `msgvault build-cache` once at the end.
