### Bug fixes

- Settings no longer sends an API key from an environment variable to a new
  server when you change the endpoint of an AI provider. For text and visual
  embeddings it clears `api_key_env`. For person enrichment it refuses the
  change while the daemon has the key; edit `config.toml` instead.
