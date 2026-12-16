### Bug fixes

- Fast metadata search, including MCP `search_metadata`, now hides deduplicated messages and shows restored copies immediately after undo in automatic mode. When deduplication, undo, or another change invalidates message facts across the dataset, forced DuckDB search reports the cache as unavailable until it refreshes.
