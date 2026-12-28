### Bug fixes

- `merge-account` can merge an older Beeper Messenger source with one from a
  self-hosted Meta bridge. Each self-hosted Meta source joining Messenger
  history needs at least one chat recorded as `facebookgo`, even when both
  sources use the same bridge. A `meta` bridge type without Messenger evidence
  blocks the merge, as does a conflicting bridge type on either side. Sources
  with no network information can still merge.
- `merge-account` now refuses to merge Messenger history with another
  recognized network, even when the Messenger source is known only from its
  chats' bridge type or both share an unrecognized service name.
