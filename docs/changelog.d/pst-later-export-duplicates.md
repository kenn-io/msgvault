### Bug fixes

- Importing a newer export of an Outlook PST mailbox no longer adds mail you already imported a second time. Messages without a Message-ID are still added again. To clean up copies an earlier import added, run `msgvault deduplicate` (SQLite archives only).
