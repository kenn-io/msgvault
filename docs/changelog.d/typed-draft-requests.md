### Upgrade notes

- HTTP clients that manage drafts must send typed requests to
  `POST /api/v1/cli/draft`. The generic CLI runner no longer accepts draft commands.
