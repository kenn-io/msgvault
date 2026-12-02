### Bug fixes

- `msgvault deduplicate --delete-dups-from-source-server` no longer hides duplicates when the deletions folder can't be written at the start. It names the folder and hides nothing, so you can fix the folder and rerun.
- With that option, `deduplicate` prints the batch's undo command before merging. If a run fails after hiding copies but before staging every planned server deletion, it tells you to undo the batch and rerun.
