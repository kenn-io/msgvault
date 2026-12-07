### Improvements

- `msgvault daemon status` now names the background tasks that are waiting to
  start, such as vector index preparation during an archive upgrade, and any
  task that failed. `GET /api/v1/health` lists every background task and its
  state for callers with the full API key.
- A background task that fails or crashes now stops the daemon with an error
  that names the task. Before, a crash in a background task ended the process
  without closing the archive.
