### Bug fixes

- When a provider message ID matches several messages, `show` and `export attachments` now ask for the numeric ID from search results before displaying a message or saving files. The check counts every message with that provider ID, including copies hidden by deduplication.
