### Bug fixes

- PostgreSQL semantic search now accepts embedding models with 2,001 to 16,000 dimensions, including 4,096. It compares full vectors without an HNSW index, which can take longer on large archives.
