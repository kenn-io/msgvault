### Improvements

- `msgvault account list` (`list-accounts`), the web Sources table, and the
  Account picker now hide sources retired by a merge. Use `--include-retired`
  to see those sources and their successors in the CLI. Unmerged history-only
  sources stay visible.
