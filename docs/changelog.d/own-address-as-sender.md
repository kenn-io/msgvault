### Bug fixes

- The incoming-only filter of the change feed and MCP event subscriptions no
  longer skips an email that only has your address as its sender. Any sender can
  enter that address. For Gmail, IMAP and Microsoft accounts, a message now counts
  as yours if it is in the Sent or Drafts folder.
- Such an email in a Microsoft account is no longer reported as sent by you, and
  people it copies no longer count as people you have written to.
