### Bug fixes

- Refuse SQL queries that hide a second statement behind an unusual comment or
  string. `POST /api/v1/query`, `/api/v1/query/archive`, and the MCP SQL tool
  accepted some of these as read-only and could write files. DuckDB itself now
  confirms that a query is one read-only statement before it runs.
