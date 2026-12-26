### Bug fixes

- `msgvault query` prints decimal values such as invoice amounts and their sums as plain numbers in JSON, CSV, and table output. An amount of 12.30 now appears as `12.3` instead of `map[Scale:4 Value:123000 Width:22]`.

### Upgrade notes

- The API schema moves to 6.0.0, so a `msgvault` CLI and a server from before this release refuse to work with ones from after it. Upgrade both together. API clients that run SQL queries must read decimal values as JSON numbers instead of objects with `Width`, `Scale`, and `Value`.
