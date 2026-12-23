### Bug fixes

- Importing an Outlook PST file now keeps the sender, body, and attachments of messages whose saved headers start with a line that is not a header, such as `Microsoft Mail Internet Headers Version 2.0`. These messages used to be archived with a parse error in place of the body.
