### New features

- [`draft-compose`](cli-reference.md#draft-compose) and
  [`draft-forward`](cli-reference.md#draft-forward) now work on Gmail sources,
  not only IMAP. Each draft starts a new Gmail thread and goes through the same
  managed lifecycle as Gmail reply drafts, so `draft-get`, `draft-edit` and
  `draft-delete` work on it. A forwarded draft keeps its attachments through
  edits. Delegated tokens with `draft.create` can compose Gmail drafts.
