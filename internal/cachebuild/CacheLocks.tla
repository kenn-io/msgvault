---- MODULE CacheLocks ----
\* Rule for cache_locks_go2tla_test.go. The stubs there make a lockTaken object
\* for each lock the caller takes and a lockReleased for each it gives back.
EXTENDS GoData, FiniteSets

EveryLockReleased ==
  GoDone("Caller") =>
    Cardinality(GoObjects("lockTaken")) = Cardinality(GoObjects("lockReleased"))
====
