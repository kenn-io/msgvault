### New features

- Let an MCP assistant read person fact claims with optional evidence and decisions, and pins. For pin and tracking writes, standalone `msgvault mcp` needs `--allow-person-fact-writes`; its HTTP mode also needs `--http-allow-writes`. Native `msgvault serve` needs `--mcp-allow-writes` and `--mcp-allow-person-fact-writes` on `/mcp/writes`. HTTP writes require protocol `2026-07-28` or newer. Each call requires client confirmation; the client must obtain user approval.
