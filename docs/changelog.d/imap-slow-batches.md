### Bug fixes

- IMAP sync now finishes folders with large messages on servers that close slow
  connections, such as Yahoo. When a group of messages can't download before the
  connection closes, msgvault asks for smaller groups, down to one message at a
  time.
