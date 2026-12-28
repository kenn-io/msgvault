### Bug fixes

- An emailed invitation with an extreme repeat interval, thousands of events, or very long calendar lines no longer crashes or stalls sync. msgvault keeps the email and skips the calendar part when it holds more than 500 events or 5,000 attendees.
- Many repeating events from email no longer make the calendar listing fail. When more than 2,000 repeating events overlap a window, synced calendars come first, then the newest emailed events. The `unexpandable` list says what was left out.
- Listings that repeat very long attendee lists now leave attendees out of later occurrences instead of running out of memory, and report the event under `unexpandable`.
- One event with a date in year 0 no longer breaks calendar listings on PostgreSQL.
