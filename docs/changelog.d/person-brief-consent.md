### Bug fixes

- Brief generation now explains when provider consent is missing. Run `msgvault person provider consent` to review the provider disclosure, then rerun it with `--yes` to grant consent; if you changed the provider since the daemon started, also run `msgvault daemon restart`.
