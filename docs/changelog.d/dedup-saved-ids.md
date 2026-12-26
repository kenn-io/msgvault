### Bug fixes

- Saved message and attachment IDs no longer open a copy that deduplication hid. Running `msgvault deduplicate --undo <batch-id>` restores access through the same IDs.
- `show`, `show-thread`, `export-eml`, and `export-attachments` now return an error for a hidden duplicate's numeric ID instead of retrying it as a provider ID. Previously, `show-thread` and `export-eml` could open another message with that provider ID.
