### Bug fixes

- When a Signal Android backup marks an archived message as deleted for
  everyone, msgvault now marks it as deleted and clears its displayed body
  and text preview. The archive keeps the raw record, which can contain the
  original text, along with attachments and reactions. Reimporting the original
  message restores it in place only if msgvault can match both the conversation
  and the message in the archive.
