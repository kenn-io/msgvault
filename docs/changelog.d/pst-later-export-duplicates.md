### Bug fixes

- Importing a newer export of an Outlook PST mailbox no longer adds mail you already imported a second time. Messages with no date or no usable Message-ID are still added again. To clean up copies an earlier import added, run `msgvault deduplicate` (SQLite archives only).
