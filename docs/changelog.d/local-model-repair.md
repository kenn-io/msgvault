### Improvements

- MsgVault restores missing local search models and reconnects to the built-in server automatically. Keyword search stays available while it retries.
- Default Nomic setups on local Ollama move to Granite at startup except on Intel Macs. `msgvault setup providers --local-embeddings` shows download sizes and proceeds without a prompt.
