### Bug fixes

- Keep syncing a Slack channel when one message, file, or profile has a field in
  an unexpected form or half of an emoji. One such record failed its whole page,
  so the channel never moved past it.
- Finish the Slack reply check for people in time zones where the clock change
  skips midnight, such as Chile and Cuba. It could repeat the same day forever.
