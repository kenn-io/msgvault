### Bug fixes

- When a Signal Android backup marks an archived message as deleted for
  everyone, msgvault now marks it as deleted. The message keeps its earlier
  archived text, including long messages, along with its attachments and
  reactions. Reimporting a backup that still has the original message clears the
  deletion mark only if msgvault can match both the conversation and the message
  in the archive.
