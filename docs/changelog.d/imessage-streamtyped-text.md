### Bug fixes

- Rerun `import-imessage` on the same `chat.db` to recover previously unreadable text. The importer now reads UTF-16 in either byte order when a byte order mark is present. Odd byte counts and unpaired surrogates remain unreadable. Without a byte order mark, the importer tries only UTF-8.
- iMessage imports accept the typedstream eight-byte integer tag (`0x87`) and the imsgcrawl-compatible form (`0x83`) for string lengths. Both forms were tested with synthetic data.
- iMessage imports replace NUL with U+FFFD in stored text and snippets so PostgreSQL can save the message. The raw record keeps the original text and source bytes.
