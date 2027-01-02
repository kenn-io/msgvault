### Bug fixes

- An agent token without `calendar.event.read` no longer sees archived calendar
  events in search results, message lists, aggregates, statistics, the change
  feed, or attachment reads, even when its grant includes a calendar source.
- Sign-in code masking for agents without `verification.read` now catches Steam
  Guard codes, hyphen-grouped letter codes such as `DWM-PTX`, and codes written
  before hyphenated phrases such as `one-time passcode`.
