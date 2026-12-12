### New features

- `[email_push] imap_source_ids` opts scheduled IMAP sources into a read-only INBOX IDLE listener that starts the existing sync as soon as the server reports new mail, instead of waiting for the next cron run. The enabled schedule keeps covering other folders and missed changes, and servers without IDLE fall back to it.
