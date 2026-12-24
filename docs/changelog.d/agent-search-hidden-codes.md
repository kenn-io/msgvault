### Bug fixes

- An agent without `verification.read` can no longer find out a hidden sign-in code
  by searching for parts of it. Its searches leave out messages with such a code,
  and messages that were not checked yet. After the upgrade, msgvault checks the
  archive once in the background.
