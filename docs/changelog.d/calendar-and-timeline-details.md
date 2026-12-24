### Bug fixes

- `show` prints a calendar event's status, start, end, and time zone, so a cancelled meeting no longer looks like it's on. `show --json` and `show-thread --json` include these details in a `calendar` object.
- All-day events count on their own date in the relationship activity calendar, and clicking that date lists them.
- A person's timeline now says when some repeats of a recurring meeting may not be shown.
- The timeline leaves out Google Calendar working locations and labels focus time. `calendar events --json` includes the event type Google Calendar sets.
- Meeting suggestions rank timed events ahead of all-day events when they share the same number of attendees.
- The timeline shows the names of group chats and channels, and of other chats when no person is known.
