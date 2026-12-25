### Bug fixes

- Chatwoot inboxes with very long emails now sync. A list of conversations over
  32 MB stopped every sync before it read any message.
- Beeper sync no longer misses new messages in quiet chats after one message with
  a date in the future. The next sync checks every chat again.
- One audio file with an extremely long or damaged name no longer stops other
  recordings from being sent to Docbank.
- On PostgreSQL archives, an attachment that claims an impossible size or length,
  such as a Discord recording, no longer stops the sync. The value is left empty.
