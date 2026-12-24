### Bug fixes

- `pkg/archive` with a selected PostgreSQL schema now looks for built-in functions before it looks in the schema of the pgvector extension. Before, a function with the same name in that schema replaced the built-in one.
