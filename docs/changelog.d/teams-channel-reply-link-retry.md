### Bug fixes

- When `sync-teams` can't save the link from a channel reply to its parent message, it now reports the channel and tries again on the next sync. Previously, replies in older threads could stay unlinked until you ran it with `--full`.
