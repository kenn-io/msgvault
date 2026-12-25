### Bug fixes

- Email import and sync now save named files even when the sender didn't mark them as attachments or inline. You can also open and export the original email returned in a bounce notice as `attached-message.eml` when it has no filename. Existing mail isn't automatically rescanned. To restore missing attachments from a saved Gmail message, run `msgvault repair-derived --attachment-message <message-id> --source-id <source-id>`. If missing files prevent forwarding an archived IMAP message, forward it from your mail client.
