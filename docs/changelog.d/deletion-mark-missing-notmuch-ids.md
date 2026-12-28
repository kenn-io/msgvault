### Bug fixes

- `msgvault deletion mark-missing` no longer marks kept mail as deleted when its Message-ID has non-UTF-8 bytes, or when it has no From, To, or Subject and notmuch therefore leaves it out of the listing.
- `msgvault deletion mark-missing --notmuch` also marks deleted mail that has no usable Message-ID. Use it only with a listing from `notmuch search`.
