### New features

- Let an MCP assistant inspect people sweep status and history, including a configured provider filter. With `--allow-sweep-writes`, it can also run a sweep with approval for each call; the approval names the provider, its fingerprint, and the run's limit. The tools need daemon API schema 5.54.0. `person sweep run --person` now reconciles only that person, and `--if-fingerprint` refuses a run whose provider changed.
