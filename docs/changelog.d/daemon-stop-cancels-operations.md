### Improvements

- Stopping the daemon no longer waits for a running import, sync, or deletion
  run. The daemon cancels the run, which saves its progress, and running the
  same command again continues it. A stop now takes at most 60 seconds; it
  used to wait up to 30 minutes for the operation to finish.
- A daemon that takes more than 10 seconds to stop prints what it is still
  waiting for. If it cannot stop in time, the error says that the archive was
  left open for the work still running, and that it is released when the
  daemon's process exits.
