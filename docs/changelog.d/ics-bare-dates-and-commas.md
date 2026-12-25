### Bug fixes

- Calendar files with all-day events whose dates lack `VALUE=DATE` now import instead of failing. Events from such invitations in email you already archived are added on the next sync or import.
- Calendar event titles, places, and notes are no longer cut off at an unescaped comma. Events already cut off stay that way until a newer version arrives:
  - Emailed invitations keep their cut-off text unless the organizer sends an update.
  - For `.ics` files, export the calendar again and import the new file under the same `--identifier`. Events with a higher `SEQUENCE`, or the same `SEQUENCE` and a later `DTSTAMP`, are corrected in place; importing the same file again changes nothing. If events are still cut off and the file holds every event you want to keep, run `msgvault remove-account <identifier> --type ics`, which permanently deletes that calendar's archived events, then import the file again.
  - For CalDAV, events edited on the server are corrected on the next sync. To correct the rest, run `msgvault remove-account <identifier> --type caldav`, which permanently deletes that calendar's archived events, then `msgvault source caldav sync`. Events deleted from the server won't come back.
