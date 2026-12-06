### Bug fixes

- `msgvault embeddings optimize` now finishes building the semantic search accelerator while ongoing syncs append new message embeddings, restarting only if an already-copied vector is replaced or deleted.
