### Bug fixes

- MCP `list_messages` and `get_message` now return names and email addresses separately for To, Cc, and Bcc recipients when connected to the daemon.
- MCP `get_message_records` now shows the hotel as the merchant when an invoice lists both the hotel and a booking agency. The next analytics build refreshes existing records.
