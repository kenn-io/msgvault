### Bug fixes

- `export-messages` now includes `calendar` state (such as `cancelled`) on calendar event records while keeping event text intact, marks unsent outgoing and draft messages with `unsent`, compares SQLite offset timestamps as UTC instants against `--start`/`--end`, preserves WhatsApp chat order when timestamps tie, and refuses blank `--source` and `--message-type` filters in both CLI and MCP `export_person_messages`.
