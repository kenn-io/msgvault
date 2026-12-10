### New features

- Added opt-in native MCP Events (`[mcp_events] enabled = true`) for `msgvault.messages.changed` webhook wakeups on individual conversations when new or updated recent messages appear. Writable owner MCP transports advertise the capability on modern sessions (`2026-07-28+`) and send content-free Standard Webhooks signed HTTPS pings so clients can read `list_changes` with their own cursor without polling.
