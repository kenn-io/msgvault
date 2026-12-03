### Bug fixes

- Matrix sync continues with other rooms when a room refuses access. Sources shows the run as Partial, and `sync-matrix` reports each refused room and its server reason before exiting with a non-zero status. The next sync retries the room and retrieves missed messages when access returns, even if the room is quiet.
