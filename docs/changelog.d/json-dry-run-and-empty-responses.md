### Bug fixes

- `msgvault attribute-definition create --dry-run --json` now prints JSON, with `dry_run` set to `true` and the validated request under `definition`. It printed text before.
- Commands that create a record, such as `msgvault organization create` and `msgvault organization attribute set`, now fail when the daemon's response has no body. They reported an empty record as a success before.
