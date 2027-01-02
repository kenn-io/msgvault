### Bug fixes

- `find-chat` no longer waits 10 seconds behind a running import, sync, or background job. When no chat updates are queued it reads the membership index immediately, and when updates are queued it waits briefly before falling back to reading membership from messages.
