### Improvements

- Discord sync now records the archiving bot's own emoji reactions in the
  `reactions` table. Run `msgvault sync-discord --full` to include messages
  older than the edit-rescan window.
