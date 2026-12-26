### Bug fixes

- `show` prints a calendar event's status, start, end, and time zone, so a cancelled meeting no longer looks like it's on. `show --json` and `show-thread --json` include these details in a `calendar` object.
- A person's activity calendar marks all-day events on their own date in every time zone, and clicking that date lists them. West of UTC, they were marked a day early.
- A person's timeline says when it may leave out some repeats of a recurring meeting.
- The timeline leaves out Google Calendar working locations and labels focus time. `calendar events --json` includes Google's event type as `event_type`.
- When suggested events share the same number of attendees with a meeting note, timed events rank ahead of all-day ones.
- The timeline shows the names of group chats and channels, and of other chats when no person is known.
