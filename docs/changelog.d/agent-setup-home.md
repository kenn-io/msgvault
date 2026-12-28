### Bug fixes

- Codex could open the default archive instead of your custom folder or remote
  server. Run `msgvault agent setup` again with your shell variables set.
  Setup saves the absolute `MSGVAULT_HOME` path when that variable is set. It
  saves the five `MSGVAULT_REMOTE_*` variable names only when at least one of
  them is set, and the name of your key variable when
  `MSGVAULT_REMOTE_API_KEY_ENV` or `[remote] api_key_env` in config.toml names
  one. Codex forwards those variables when they're set where you start it. Setup
  never saves the key.
