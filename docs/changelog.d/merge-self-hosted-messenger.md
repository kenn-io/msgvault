### Bug fixes

- `merge-account` can merge an older Beeper Messenger source with one from a
  self-hosted Meta bridge when at least one of the bridge's chats is recorded as
  Messenger and no chat in either source is recorded as another network. Chats
  recorded only as `meta` neither prove nor block the match. If the proof is
  missing, the error tells you to run `msgvault sync-beeper --full`.
- `merge-account` now refuses sources with different recognized Beeper networks
  even when they share an unrecognized service name.
