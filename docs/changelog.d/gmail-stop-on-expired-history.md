### New features

- **Stop Gmail sync when History expires.** Set `gmail_stop_on_expired_history = true` on a Gmail `[[accounts]]` entry in `config.toml` to pause automatic full-sync recovery when Gmail History expires, leaving recovery to an explicit `msgvault sync --recover-expired-history --source-id <id>` (or an unfiltered `sync-full` to resume).
