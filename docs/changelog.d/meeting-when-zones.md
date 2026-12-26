### Bug fixes

- Calendar events and meeting notes now show the time zone on the `When:` line. To refresh existing entries:
  - For imported `.ics` files, run `msgvault repair-derived --source-type ics`. Importing the same file again skips unchanged events. For CalDAV, run `msgvault repair-derived --source-type caldav`.
  - For invitations received by email, run `msgvault repair-derived --identifier <mail-source-identifier>` for the account that received them.
  - For Google Calendar, run `msgvault sync-calendar <account> --full`. Microsoft calendars refresh on the next sync.
  - For Circleback, Granola, Muesli, and Notion, run the source’s sync command with `--full`. Notion can refresh only the meetings it returns, up to 50.
  - For the meeting import API, send the meeting again with updated content. An unchanged submission keeps the old text.
