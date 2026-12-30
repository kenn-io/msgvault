### Bug fixes

- Stopping, restarting, or updating MsgVault no longer waits for the statistics rebuild that follows a change to your addresses. With default settings, the next start redoes it. If you set `min_rebuild_interval`, it can wait until that interval ends; if you set `auto_build_cache = false`, run `msgvault build-cache`.
