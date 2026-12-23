### Bug fixes

- Calendar files with all-day events whose dates lack `VALUE=DATE` now import instead of failing. Run `msgvault repair-derived` to add events from such invitations in email you already archived.
- Calendar event titles, places, and notes are no longer cut off at an unescaped comma. Importing the same `.ics` file again doesn't repair events already cut off. If the file still holds every event you want to keep, run `msgvault remove-account <identifier> --type ics`, which permanently deletes that calendar's archived events, then import the file again. For CalDAV, remove the calendar with `--type caldav` and run `msgvault source caldav sync`; events deleted from the server won't come back.
