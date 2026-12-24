### Bug fixes

- `deduplicate` no longer hides an email behind a different one that has the same Message-ID, such as two scans from a device that uses one ID for every mail. It compares text, attachments, and date first, and the report says how many IDs are shared.
