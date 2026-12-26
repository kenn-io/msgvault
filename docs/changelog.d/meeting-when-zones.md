### Bug fixes

- Calendar events and meeting notes now show the time zone on the `When:` line. To refresh existing entries:
  - For imported `.ics` files, run `msgvault repair-derived --source-type ics`.
  - CalDAV events and invitations received by email refresh on the next sync.
  - For Google Calendar, run `msgvault sync-calendar <account> --full`, adding `--all-calendars` to include view-only calendars. Microsoft calendars refresh on the next sync.
  - For Circleback, Granola, Muesli, and Notion, run the source’s sync command with `--full`. Notion can refresh only the meetings it returns, up to 50.
  - For the meeting import API, send the meeting again with updated content. An unchanged submission keeps the old text.
