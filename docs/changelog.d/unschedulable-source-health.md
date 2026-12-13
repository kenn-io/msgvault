### Bug fixes

- Unschedulable sources (Beeper sources awaiting re-anchor, or sources excluded by config or omitted from a configured allowlist) no longer count toward `failing_sources` or keep `/health` in `degraded`. They now appear separately in `attention_sources` and report `"status": "needs_attention"` when no scheduled source is failing.
- Beeper re-anchor skip logs, `/api/v1/sources/status` (`sync_unavailable_hint`), `msgvault daemon status`, and the Sources panel now include both recovery paths: `msgvault sync-beeper reanchor --account <id>` when the account still exists, and `msgvault update-account --source-id <id> --history-only` when it is gone.
