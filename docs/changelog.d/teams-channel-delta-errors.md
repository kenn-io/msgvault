### Bug fixes

- When a Teams channel's stored cursor fails with an error other than expiry, count one sync error with its reason and retry the same cursor on the next sync. msgvault used to reread the whole channel and count no error.
