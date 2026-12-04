### New features

- `GET /api/v1/search` now accepts `mode=auto`, which runs hybrid search when vector search is ready and falls back to full-text search in the same HTTP 200 response with `mode: "fts"` and `fallback_reason` otherwise. Embedded `pkg/archive.Server` hosts can also transition vector status between disabled and initializing in place via `SetVectorInitializing` and `SetVectorDisabled`.
