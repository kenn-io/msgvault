### Bug fixes

- `merge-account` can merge an older Beeper Messenger source with one from a
  self-hosted Meta bridge. Each self-hosted Meta source joining Messenger
  history needs at least one chat recorded as `facebookgo`, even when both
  sources use the same bridge. A conflicting bridge type on either side blocks
  the merge.
- `merge-account` now refuses sources with different recognized Beeper networks
  even when they share an unrecognized service name.
