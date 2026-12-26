### Bug fixes

- `source beeper sync --limit` no longer leaves out new messages for good when it stops partway through a finished chat. The next sync fetches the rest. To fetch messages an earlier limited sync left out, run `source beeper sync --full` once.
- After `source beeper sync reanchor` with `keep-history`, a sync that stops early or fails partway through a chat's newer messages no longer leaves the rest out. The next sync continues where it stopped and still skips the older messages.
