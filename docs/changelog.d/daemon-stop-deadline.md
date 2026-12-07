### Bug fixes

- Stopping the daemon during a long read now ends the read after 10 seconds
  and exits cleanly. Before, a read still running ten seconds into a stop made
  the daemon exit with an error without closing the archive database.
- Stopping the daemon while an import, sync, or other archive operation runs
  now waits for that operation under one 30-minute deadline and exits cleanly
  when it finishes. Before, the daemon reported a shutdown error after about 30
  seconds even when the operation succeeded.
