### Bug fixes

- Sizes of 1 TB or more now show in TB in the web app and command output. A 2 TB
  archive showed as "2048.0 GB" in the web app and "2097152.00 MB" in
  `msgvault stats`.
- Command totals, such as the size in `msgvault stats` and the amount downloaded
  by a sync, now use the unit that fits, from B to TB. They were always in MB.
- A size just under 1 MB or 1 GB now shows as "1.0 MB" or "1.0 GB" in the web app,
  not "1024 KB" or "1024.0 MB". Sizes in command lists round the same way.
