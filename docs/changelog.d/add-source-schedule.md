### Bug fixes

- A mailbox added from **Add source** in the web app (IMAP, Gmail, or Microsoft) now gets the daily sync schedule, without a restart, so new mail keeps arriving. Its row in Sources shows the next sync time and **Sync now**. Adding a mailbox again that has no schedule gives it one; a saved schedule, including one turned off, is kept.
- A scheduled Gmail account that has never finished a full, unfiltered sync (for example, only `sync-full --limit` or `--after`) now downloads the whole mailbox on its next scheduled sync or Sync now, instead of failing.
