### Bug fixes

- One message, meeting or attachment with an impossible date or size no longer
  stops the search cache or the activity timeline from updating. Such a date is
  left out of the timeline, and such a size counts as unknown.
- A provider that reports an impossible charge or token count for people
  enrichment can no longer break the cost totals, which could keep the daemon
  from starting.
