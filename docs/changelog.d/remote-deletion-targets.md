### Bug fixes

- Stop IMAP deletion from removing the wrong message when the server has
  renumbered a mailbox since the batch was staged. IMAP batches staged by an
  earlier version must be staged again after a sync.
- Keep the original message when an IMAP server without the MOVE command fails
  to copy it to Trash. Previously the message could be deleted anyway.
- Refuse to stage deletions from search words while the full-text index is
  incomplete, in the Web UI, CLI, and MCP. A message missing from the index could
  be staged even though it contained an excluded word.
- Count a staged IMAP message as failed, not as deleted, when it is no longer in
  the folder where it was staged, for example because you moved it in another
  mail app.
