### Bug fixes

- `msgvault query` and the MCP `query_sql` tool stop with an error when a result needs more than 256 MiB of memory. Before, one query could use up the memory of the daemon.
