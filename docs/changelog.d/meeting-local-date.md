### Bug fixes

- `msgvault meetings actions` and untitled Granola and Circleback meetings ("Meeting on 2026-12-23") now show the local date of the meeting. They showed the UTC date, which could be a day off. Dates follow `[activity] timezone` if you set it, otherwise your computer's time zone. To rename meetings you already synced, run `msgvault sync-granola --full` or `msgvault sync-circleback --full`.
