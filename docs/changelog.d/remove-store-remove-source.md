### Upgrade notes

- Go programs that embed `pkg/archive` can no longer call `Store.RemoveSource`. Use `Archive.PurgeSource`.
