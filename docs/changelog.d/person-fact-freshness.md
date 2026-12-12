### New features

- Person fact claims now show whether each claim is a fact, event, or preference, and whether its evidence is fresh, stale, or expired. `msgvault person facts claims` adds `KIND` and `STATUS` columns, and the Directory claim history shows the same values. A claim stays fresh while its newest supported evidence is less than 365 days old for facts, 7 days for events, and 90 days for preferences. Every claim expires at its end date.
