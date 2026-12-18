### Bug fixes

- Archiving a new chat room or changing a room's tier no longer reads every message and recipient in a SQLite archive to list that room's participants. On large archives that read took minutes while holding the write lock, which stalled chat syncs and made other writers fail with `database is locked`.
