### Bug fixes

- `msgvault meetings actions`, `meetings --after`/`--before`, and untitled meetings ("Meeting on 2026-12-23") now use the local date of the meeting. They used the UTC date, which could be a day off. Dates follow `[activity] timezone` if you set it, otherwise your computer's time zone. To rename meetings you already synced, run your meeting sync command with `--full`, such as `msgvault sync-granola --full`.
