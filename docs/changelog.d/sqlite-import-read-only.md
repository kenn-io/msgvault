### Bug fixes

- iMessage imports now open the intended `chat.db` even when its path contains
  `#`, `?`, `%` or a symlink followed by `..`. If a required table is missing,
  the import names it before copying any messages.
- iMessage and Signal Android imports read committed changes from the SQLite
  write-ahead log without writing them back to the source database on close.
