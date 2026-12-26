### Bug fixes

- MCP `search_metadata` and `search_message_bodies` no longer return messages deleted from their source, so deleted messages cannot crowd active ones out of a page. To search deleted messages, use `msgvault search receipt --deletion-scope deleted`, or `--deletion-scope any` to include both.
