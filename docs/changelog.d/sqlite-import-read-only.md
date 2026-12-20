### Bug fixes

- iMessage imports now open the intended `chat.db` when its path contains `#`,
  `?` or `%`. If a required table is missing, the import names it before
  copying any messages.
- Signal Android imports open the backup database read-only, so closing the
  import no longer checkpoints its write-ahead log into the source.
