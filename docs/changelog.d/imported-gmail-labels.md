### Bug fixes

- Mailbox file imports now read Gmail labels only from the header that Google
  Takeout adds. A sender could put labels such as "Sent" on a message, and
  duplicate cleanup then kept that message instead of the real one.
