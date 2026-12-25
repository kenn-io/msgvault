### Bug fixes

- `msgvault meetings actions` and the "Meeting on <date>" names of untitled Granola and Circleback meetings now show the day the meeting happened, in your `[activity] timezone` or, with none set, your computer's time zone. Both used the UTC date before. Already synced meetings keep their old names until you run `sync-granola` or `sync-circleback` with `--full`.
