### Bug fixes

- `msgvault archive` and `msgvault unarchive` now exit 3 (invalid value) when `--message` is 0 or negative, and 2 (usage) when `--message` is missing. Both cases used to exit 1.
