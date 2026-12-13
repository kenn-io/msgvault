### Bug fixes

- SQLite archives now set `PRAGMA journal_size_limit` to 64 MiB on every connection and attempt a truncating WAL checkpoint after syncs and on a 15-minute daemon check whenever the `-wal` file reaches 256 MiB, so long-lived WAL spikes shrink without waiting for daily maintenance. Daily SQLite maintenance also waits longer per checkpoint attempt (5 seconds) and retries five times across about 100 seconds.
- The daemon's failing-source monitor refreshes immediately only after failed scheduled runs instead of after every scheduled sync, and uses a new partial index (`idx_sync_runs_failed_order`) so checks skip completed sync history. Adding this index bumps the archive schema version to 68, so older msgvault binaries refuse the upgraded archive.
