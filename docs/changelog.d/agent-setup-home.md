### Bug fixes

- Codex now opens the right archive when you keep it in a custom folder.
  `msgvault agent setup` records the `MSGVAULT_HOME` folder for Codex; before,
  Codex could open the default folder instead. If you use `MSGVAULT_HOME`, run
  setup again with it set, and again whenever you move the folder.
