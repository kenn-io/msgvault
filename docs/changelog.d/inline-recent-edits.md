### Improvements

- Normal and scheduled Inline syncs now check for edits in a range of 50 IDs
  ending at each chat's newest archived message. Quiet chats in the MCP
  catalog are checked on the first sync after 24 hours. Use `--full` for
  older edits, reaction-only changes, or another edit in the same second as
  the archived edit.
