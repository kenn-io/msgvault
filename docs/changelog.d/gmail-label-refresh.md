### New features

- [Refresh archived Gmail labels](cli-reference.md#refresh-archived-gmail-labels)
  with `msgvault sync-full <account> --refresh-labels`. It replaces the labels
  of messages already in the archive from Gmail's current state, without
  downloading their originals again or archiving mail the archive never held.
