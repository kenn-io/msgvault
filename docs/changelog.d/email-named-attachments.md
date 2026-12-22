### Bug fixes

- Email import and sync now save files that the sender named but didn't mark as attachments or inline, such as PDF, text, and HTML files. Mail already in your archive isn't rescanned for them. To add the missing files to an archived Gmail message without downloading it again, run `msgvault repair-derived --attachment-message <message-id> --source-id <source-id>`.
