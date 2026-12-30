### Bug fixes

- Feed sync now keeps items that share a link and have no ID when the feed lists them together with different publication times. Run `msgvault source feeds sync --full` to recover items dropped earlier, if the feed still lists them together.
