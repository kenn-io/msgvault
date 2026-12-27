### Improvements

- Default Nomic setups on local Ollama move to Granite at startup except on Intel Macs. `msgvault setup providers --local-embeddings` shows download sizes and proceeds without a prompt.
- MsgVault now stores built-in text and picture search models in its data directory so clearing the system cache keeps them intact. Custom model directories still take precedence.
