### Bug fixes

- Commands now stop on a blank filter and name it. Before,
  `deduplicate --account "$ACCOUNT" --yes` with `ACCOUNT` unset hid duplicates
  in every account.
