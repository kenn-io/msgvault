### Bug fixes

- Importing a newer export of an Outlook PST mailbox no longer adds mail you already imported a second time. To clean up copies an earlier import added, run `msgvault deduplicate` (SQLite archives only).
