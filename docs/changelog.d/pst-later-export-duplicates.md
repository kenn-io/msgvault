### Bug fixes

- Importing a newer export of an Outlook PST mailbox no longer adds mail you already imported a second time. Attachments that mail lacks, for example because you used `--no-attachments`, are added to the message already saved. An email with the same Message-ID, date, and sender but a different subject, text, or files is kept on its own. Messages with no date or no usable Message-ID are still added again. PST import now also lists an inline text or HTML file that has no name as an attachment called `attachment`.
