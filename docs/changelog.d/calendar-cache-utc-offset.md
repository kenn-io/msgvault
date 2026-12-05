### Bug fixes

- Google Calendar events now store `sent_at` in UTC, and `build-cache` converts offset-bearing SQLite `sent_at` strings through `TIMESTAMPTZ` in UTC on both the SQLite scanner and CSV fallback paths. Existing archives rebuild once via a cache schema bump so cached event times and UTC day buckets match SQLite without a resync.
