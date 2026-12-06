### Bug fixes

- Google Calendar events now store timestamps in UTC, and `build-cache` normalizes offset-bearing SQLite event timestamps to UTC. Existing archives rebuild their analytics cache once on upgrade so cached event times and UTC day buckets match SQLite without a resync.
