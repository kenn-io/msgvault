### New features

- **Find the parent of a reply.** MCP `get_message`, `show-message`, and the HTTP API message detail return `reply_to_message_id`, the ID of the parent message. The field is left out when no parent is linked or the parent is not visible to the reader.
