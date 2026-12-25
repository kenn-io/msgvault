### Bug fixes

- Changing or deleting a whole calendar series now needs permission for guest
  changes when any single occurrence has guests, not only when the series itself
  has them.
- An agent with `message.read` can no longer read calendar events as messages.
  That now also needs `calendar.event.read`, as the calendar reads already did.
