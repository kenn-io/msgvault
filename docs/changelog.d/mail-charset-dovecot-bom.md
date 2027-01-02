### Bug fixes

- Email messages, headers, calendar parts, and attachment names declared as `ISO-8859-1` or `US-ASCII` now decode Windows-1252 bytes (`0x80`–`0x9F`) as curly quotes, dashes, and the euro sign instead of dropping them as control characters.
- `import-maildir` now transparently decompresses Dovecot gzip-, zstd-, and bzip2-compressed messages while enforcing message size limits, and reports corrupt or unsupported compressed files as errors instead of saving unreadable placeholder messages.
- `import-mbox` and `import-eml` now strip a leading UTF-8 byte-order mark (BOM) so exports saved with a BOM keep their first message and first header.
