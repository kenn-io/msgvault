### Bug fixes

- Importing a newer export of an Outlook PST mailbox no longer adds mail you already imported a second time. Mail already imported keeps the attachments it has. If some are missing, for example because you used `--no-attachments`, a later export that has them all adds a complete copy of the message next to the first. Messages with no date or no usable Message-ID are still added again. To clean up copies an earlier import added, run `msgvault deduplicate` (SQLite archives only).
