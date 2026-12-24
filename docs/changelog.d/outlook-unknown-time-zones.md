### Bug fixes

- Outlook events in a time zone msgvault doesn't know now appear in the calendar. All-day events keep their dates. Repeating events use the mailbox's time zone, or UTC if that is unknown too, so they are only approximate: meetings may be an hour or a day off, and cancelled ones may still show. Their text says so. Events already archived appear after the next `sync-calendar`.
