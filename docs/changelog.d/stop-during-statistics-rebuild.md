### Bug fixes

- Stopping, restarting, or updating MsgVault no longer waits for the statistics rebuild that follows a change to your addresses. With default settings, the next start redoes it. If you set `min_rebuild_interval`, it can wait until that interval ends; if you set `auto_build_cache = false`, run `msgvault build-cache`. On macOS and Windows, the next statistics rebuild now deletes the temporary copy of mail data that an interrupted one leaves, unless the database's drive was too full to hold that copy.
