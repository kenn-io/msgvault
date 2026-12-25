### Bug fixes

- Later `sync-teams` runs now archive new and edited replies in Teams channel threads, however old the thread is. The first run after upgrading takes longer because it reads every channel thread once to pick up missed replies. Later runs with `--limit` skip this catch-up.
