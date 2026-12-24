### Bug fixes

- Outlook events in a time zone msgvault doesn't know now appear in the calendar. All-day events keep their dates. Repeating events use the mailbox's time zone, or UTC if that is unknown too, and their text says that repeated times may shift by an hour. Events already archived appear after the next `sync-calendar`.
