### Bug fixes

- `msgvault deletion mark-missing` now derives notmuch's Message-IDs and `notmuch-sha1-` hashes from raw MIME headers and payloads, so kept mail with non-UTF-8 Message-IDs is no longer marked deleted, and deleted mail with missing, malformed, or >189-byte Message-IDs is marked when using a notmuch listing.
