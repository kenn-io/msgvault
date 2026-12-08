### Bug fixes

- Plaud sync now reads transcript segment start and end offsets in milliseconds
  instead of seconds, fixing inflated timestamps in archived transcripts.
  Recordings archived earlier keep their old timestamps until synced again with
  `--full`.
