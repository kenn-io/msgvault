### Improvements

- `msgvault tui` now draws at once and shows what it is connecting to. When it
  has to start the daemon, the start progress appears on that screen; before,
  the terminal stayed blank until the daemon was ready. A connection that
  fails closes the UI and prints the error, as before.
