### Improvements

- Default Nomic setups on local Ollama move to Granite at startup except on Intel Macs. If you use people search, consent again with `msgvault person provider consent --semantic-embeddings --yes` after the move. `msgvault setup providers --local-embeddings` shows download sizes and proceeds without a prompt.
- MsgVault now stores built-in text and picture search models under `~/.kenn/embeddings/` so clearing the system cache keeps them intact. Custom model directories still take precedence.
