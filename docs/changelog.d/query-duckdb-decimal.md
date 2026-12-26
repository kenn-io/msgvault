### Bug fixes

- `msgvault query` prints decimal values such as invoice amounts and their sums as plain numbers in JSON, CSV, and table output. An amount of 12.30 now appears as `12.3` instead of `map[Scale:4 Value:123000 Width:22]`.
