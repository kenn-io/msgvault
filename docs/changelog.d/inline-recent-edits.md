### Improvements

- Normal and scheduled Inline syncs now check for edits in a range of 50 IDs
  ending at the newest message archived before this sync. Quiet chats in the MCP
  catalog are checked on the first sync after about a day. The CLI connection
  also catches bot edits and repeat edits within the same second. With MCP,
  use `--full` for those edits. Both connections still need `--full` for
  older edits and reaction-only changes. After an upgrade, the CLI connection
  records missing revision numbers by rewriting up to 50 messages per chat
  once. These updates count toward `--limit`.
