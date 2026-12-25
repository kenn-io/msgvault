### Bug fixes

- Sizes of 1 TB or more read in TB. A 2 TB total read "2048.0 GB" in the web
  app, "2048.0G" in command lists, and "2097152.00 MB" in command totals such as
  `msgvault stats`, which now use B, KB, MB, GB, or TB to fit the size.
