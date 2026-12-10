### Improvements

- Scheduled Apple Messages imports on an unchanged archive and an unchanged `chat.db` no longer re-read every archived message to confirm the database is the same one. An import still refuses, before writing, any `chat.db` that conflicts with an archived message. An archive written since the last check gets one full check, and an import that processes no message skips recomputing conversation stats. PostgreSQL archives keep the full scan. Upgrading adds triggers and bumps the archive schema version to 66, so older msgvault binaries refuse the upgraded archive.
