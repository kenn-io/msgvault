### New features

- A source whose last three or more syncs failed now shows as failing. `/health` reports `degraded`, `msgvault daemon status` lists the source with its last error, and the Sources page shows how long it has been failing. Set `[sync] alert_command` to run a command when a source starts failing and when it recovers. See [Sync failure alerts](configuration.md#sync-failure-alerts).
