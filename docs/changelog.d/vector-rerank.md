### New features

- Add optional `[vector.rerank]` reranking for vector and hybrid search using the Cohere-style `/rerank` contract (defaulting to `cohere/rerank-4-pro` on OpenRouter), exposed via `msgvault search --rerank`, `GET /api/v1/search?rerank=true`, MCP `semantic_search_messages`, and daemon settings.
