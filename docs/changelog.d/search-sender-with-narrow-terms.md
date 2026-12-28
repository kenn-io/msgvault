### Improvements

- On SQLite, keyword searches that combine `from:` with a rare word or a short date range, such as `msgvault search 'from:morgan zanzibar after:2026-12-20'`, are much faster when the name matches people with many messages.
