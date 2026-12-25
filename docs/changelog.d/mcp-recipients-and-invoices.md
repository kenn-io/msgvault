### Bug fixes

- MCP `list_messages` and `get_message` now return names and email addresses separately for To, Cc, and Bcc recipients when connected to the daemon.
- MCP `get_message_records` immediately shows the hotel as the merchant when an invoice names both the hotel and a booking agency. Only existing rows in the SQL `message_records` table need the next analytics build to refresh.
