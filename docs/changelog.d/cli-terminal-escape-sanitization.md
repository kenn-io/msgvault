### Bug fixes

- Sanitize terminal escape sequences and control characters in `msgvault query --format table` output, query cache status notices, `export-eml` status lines, and `export-attachment`/`export-attachments` warnings and path summaries, and sanitize each label individually in `show-message` so an open escape sequence in one label cannot hide later labels.
