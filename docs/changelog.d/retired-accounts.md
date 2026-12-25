### Improvements

- `msgvault account list` (`list-accounts`) and the web Sources table
  now hide sources retired by a merge. Use `--include-retired`
  to see those sources and their successors in the CLI. Unmerged history-only
  sources stay visible.
