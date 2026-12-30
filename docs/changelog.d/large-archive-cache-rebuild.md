### Bug fixes

- New messages no longer trigger a full analytics cache rebuild in archives with more than 122,880 email threads or chat memberships. Cache builds and imports that add no messages no longer fail with exit code 1 in archives with that many chat memberships. Both problems could occur on macOS, on Windows, and on Linux without DuckDB's `sqlite` extension. An affected archive rebuilds its cache at most once after the upgrade.
