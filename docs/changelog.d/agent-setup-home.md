### Bug fixes

- Claude Code and Codex now open the right archive when you keep it in a custom
  folder. `msgvault agent setup` saves the `MSGVAULT_HOME` folder for them; before,
  they could open the default folder instead. If you use `MSGVAULT_HOME`, run
  setup again with it set, and again whenever you move the folder.
