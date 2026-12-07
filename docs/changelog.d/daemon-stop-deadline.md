### Improvements

- Stopping the daemon no longer waits for a running import, sync, or deletion
  run. The daemon cancels the run, which saves its progress, and running the
  same command again continues it. A stop now takes at most 60 seconds; it
  used to wait up to 30 minutes for the operation to finish.
- A daemon that takes more than 10 seconds to stop prints what it is still
  waiting for. If it cannot stop in time, the error says that the archive was
  left open for the work still running, and that it is released when the
  daemon's process exits.

### Bug fixes

- Stopping the daemon during a long read now ends the read after 10 seconds
  and exits cleanly. Before, a read still running ten seconds into a stop made
  the daemon exit with an error without closing the archive database.
- A client that stopped reading a download, or stopped sending an upload, can
  no longer keep a stopping daemon from exiting.
