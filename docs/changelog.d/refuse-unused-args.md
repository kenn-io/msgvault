### Bug fixes

- Commands now stop with an error when you add a word they don't use, instead of ignoring it. Before, `msgvault deduplicate alice@example.com --yes` ignored the address and deduplicated every account. To deduplicate one account, use `--account <name>`.
- `msgvault deletion execute` now refuses more than one batch ID. Before, it ran the first and ignored the rest.
