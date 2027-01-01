### Bug fixes

- Google Calendar sync now preserves archived event title, notes, location, attendees, and raw copy when a shared-calendar event is later marked private without details, and returns an error naming any unknown `--calendar` ID while still syncing valid ones.
- Google Calendar and GitHub sync clients now enforce per-request HTTP timeouts so silent connections no longer hang scheduled jobs.
- `import-ics` now accepts multi-event calendars missing `PRODID`, `VERSION`, or `DTSTAMP`, converts HTML descriptions to plain text while preserving link addresses, and attaches imported events to saved contacts on completion.
