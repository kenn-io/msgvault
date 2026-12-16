### New features

- Owners can follow profile creations, updates, merges and deletions with
  `GET /api/v1/people/changes` or MCP `list_person_changes`. Save a cursor to
  resume later, or use `start=now` to follow only future changes.
