### Bug fixes

- On PostgreSQL, merging two people no longer waits for unrelated message writes, and deadlocks less often with a sync that marks messages as deleted.
