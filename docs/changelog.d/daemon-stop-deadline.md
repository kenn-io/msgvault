### Bug fixes

- Stopping the daemon during a long read now ends the read after 10 seconds
  and exits cleanly. Before, a read still running ten seconds into a stop made
  the daemon exit with an error without closing the archive database.
- A client that stopped reading a download, or stopped sending an upload, can
  no longer keep a stopping daemon from exiting.
