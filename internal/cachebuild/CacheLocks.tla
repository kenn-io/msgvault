---- MODULE CacheLocks ----
\* Rules for cache_locks_go2tla_test.go. The stubs there make a lockTaken object
\* for each lock the caller takes and a lockReleased for each it gives back.
EXTENDS GoData

Name(o) == goHeap[o]["name"]

\* Per lock, so that giving one lock back twice cannot hide another that is kept.
EveryLockReleased ==
  GoDone("Caller") =>
    \A taken \in GoObjects("lockTaken") :
      \E released \in GoObjects("lockReleased") : Name(released) = Name(taken)

\* EveryLockReleased needs this: one release could not account for two takes.
TakenOnce ==
  \A a, b \in GoObjects("lockTaken") : Name(a) = Name(b) => a = b
====
