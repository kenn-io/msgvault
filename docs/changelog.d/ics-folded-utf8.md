### Bug fixes

- Calendar imports and invitations preserve non-English text when a line break splits a UTF-8 character. Importing the same file or syncing again doesn't repair events already stored garbled. To fix them, remove the calendar with `msgvault remove-account <identifier> --type ics` (or `--type caldav`), then import or sync it again. Removal permanently deletes the calendar's archived events, so re-import any older exports too; events since deleted from a CalDAV server won't come back.
