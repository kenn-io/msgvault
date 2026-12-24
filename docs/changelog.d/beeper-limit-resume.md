### Bug fixes

- `source beeper sync --limit` no longer leaves out new messages for good when it stops partway through a finished chat. The next sync fetches the rest. To fetch messages an earlier limited sync left out, run `source beeper sync --full` once.
