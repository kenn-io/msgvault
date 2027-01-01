### Upgrade notes

- When you add an account without `--config`, the daemon now resolves relative paths such as `client_secrets` from the folder containing `config.toml` instead of the folder where you ran the command.
