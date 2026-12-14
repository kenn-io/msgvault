### Bug fixes

- Gmail sync no longer reports the same attachment-repair error on every run for messages whose MIME cannot be decoded. It records the repair as inconclusive once and retries when a newer MIME decoder ships.
