### Bug fixes

- Keep a `cold` chat setting when WhatsApp migrates a direct chat from a phone
  number JID to an `@lid` ID or when an import moves messages to a new chat ID
  (such as macOS 26 renaming an iMessage chat from `iMessage;-;…` to `any;-;…`).
  Android WhatsApp imports also reuse an existing phone-number conversation when
  `jid_map` resolves the `@lid` chat to that number.
  This also works when a limit, a date filter, or a missing ID mapping hides the
  link between the old and the new chat ID.
