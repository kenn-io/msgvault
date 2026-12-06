### Bug fixes

- Beeper sources whose local message IDs were reassigned now pause instead of
  accumulating failed syncs or advising account removal. Run
  `msgvault sync-beeper reanchor --account <id>` to preview candidate anchors
  using stable provider identifiers and apply recovery with `--yes` without
  deleting archived history or changing source identity.
