### Upgrade notes

- **The archive upgrades on first start.** Starting an upgraded daemon finishes
  pending archive upgrades in the background while serving health checks and
  saved messages; CardDAV sync and publishing pause until the upgrade finishes.
  On first start, the upgrade counts each account once, recovers missing
  attachment content hashes from stored filenames, erases quoted text left in
  person fact evidence by earlier deletions, and triggers one full analytics
  cache rebuild. Upgrade the daemon and any embedded `pkg/archive` readers
  together.
