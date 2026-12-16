### Bug fixes

- Rerun `import-imessage` on the same `chat.db` to recover text from some previously unreadable messages, including those stored as UTF-16.
- iMessage imports now save messages containing NUL characters on PostgreSQL. The archive keeps the original text even if a later import cannot read the message.
