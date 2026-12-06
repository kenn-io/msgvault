### Bug fixes

- Scoped exact SQLite vector searches now filter candidate embeddings directly during vector lookup, avoid rescanning the full index, and reuse daemon message summaries for MCP semantic search.
- Semantic and similar-message searches over HTTP and MCP now return typed deadline and cancellation errors (`embedding_timeout`, `query_timeout`, `query_canceled`) with privacy-safe phase timings, retrieval mode, and cancellation origin. `GET /api/v1/search/similar` and `find_similar_messages` also report phase timings and retrieval mode on success.
