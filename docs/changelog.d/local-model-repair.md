### Improvements

- Default Nomic setups on local Ollama move to Granite at startup except on Intel Macs. People search stays on after the move. `msgvault setup providers --local-embeddings` shows download sizes and proceeds without a prompt.
- MsgVault now stores built-in text and picture search models under `~/.kenn/embeddings/` so clearing the system cache keeps them intact. Custom model directories still take precedence.
