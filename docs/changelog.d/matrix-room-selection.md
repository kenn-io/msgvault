### Bug fixes

- After you change `rooms` or `exclude_rooms` for Matrix, the next sync archives the available history that newly included rooms are missing, including messages sent while a room was excluded. Restart a running daemon for scheduled syncs to use the changed lists. To recover gaps left by an older version, run `sync-matrix --full` once.
