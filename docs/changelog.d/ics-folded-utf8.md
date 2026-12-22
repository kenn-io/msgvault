### Bug fixes

- `.ics` imports and emailed invitations preserve non-English text when a line break splits a UTF-8 character. Events already stored garbled aren't repaired. To fix imported `.ics` files, run `msgvault remove-account <identifier> --type ics`, which permanently deletes that calendar's archived events, then re-import every export you want to keep, including older ones.
