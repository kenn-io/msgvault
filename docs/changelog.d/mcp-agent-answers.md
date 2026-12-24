### Bug fixes

- When several sources share an address, MCP `search_metadata`, `search_messages`, `search_message_bodies`, `semantic_search_messages`, `find_similar_messages`, `list_messages`, and `aggregate` accept `source_id` to pick one, and the error for an ambiguous `account` lists each source's type and ID.
- MCP tools leave a chat sender's email empty when the archive has only a name, and `get_message` returns the chat's `source_conversation_id`.
- MCP `search_message_bodies` warns when a query uses `OR` or `|`, which body search does not support.
- MCP search tool descriptions now say that `-` excludes a term or filter, and list the `list:`, `message_type:`, and `conversation_id:` filters.
- MCP `get_person_agenda` returns an error code, such as `person_profile_not_found` or `task_integration_unavailable`, in place of "internal server error".
