### Bug fixes

- Codex could open the default archive instead of your custom folder or remote
  server. Run `msgvault agent setup` again with your shell variables set.
  Setup saves the absolute `MSGVAULT_HOME` path and the names of remote
  variables to forward, without saving the key.
