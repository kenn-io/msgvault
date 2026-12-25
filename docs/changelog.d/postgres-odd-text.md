### Bug fixes

- On PostgreSQL archives, one message with a character or header that the
  database cannot store no longer stops its whole source from syncing. This
  covers a NUL character or invalid UTF-8 in any saved text, and a very long
  thread reference, `Message-ID` or Matrix reaction. The original message is
  still kept exactly as received.
- An email with an unusually long or malformed `Message-ID` no longer blocks the
  Parcel delivery it mentions.
