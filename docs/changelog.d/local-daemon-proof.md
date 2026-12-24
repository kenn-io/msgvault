### Bug fixes

- Commands on the same computer now send the server API key only over a connection
  on which the daemon has proved its identity. Before, the TUI, the MCP server,
  `embeddings status --watch`, and `daemon stop` could send it to another program
  that took the port while the daemon was stopping or restarting.
