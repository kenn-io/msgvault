### Bug fixes

- Plaud sync now reads transcript segment start and end offsets in milliseconds
  instead of seconds, fixing inflated timestamps in archived transcripts.
  Recordings archived earlier are corrected automatically when a subsequent
  sync revisits them (pass `--full` if you also want to force-refresh unchanged
  projections).
