### Bug fixes

- Gmail sync no longer reports the same attachment-repair error on every run for messages whose MIME cannot be decoded. It records the repair as inconclusive once and retries when the stored message or the decoder changes. The archive schema advances to version 68 to index repair outcomes.
