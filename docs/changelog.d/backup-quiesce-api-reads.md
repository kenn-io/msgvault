### Bug fixes

- Backup freezes now drain or cancel slow in-flight API reads before checkpointing the WAL, hold new API reads until the pinned snapshot opens, and fail fast with `backup_readers_busy` naming any blocking request path and age if a reader still does not stop.
