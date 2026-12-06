### New features

- Assistants can list archived calendar events with the `list_calendar_events` MCP tool and delegated `GET /api/v1/calendar/events` requests when granted `calendar.event.read`. Results are limited to the grant's calendar sources; without `verification.read`, subjects and attendee fields carrying verification codes (including codes identified from the event description or inherited series) are masked while unrelated meeting titles stay visible.
