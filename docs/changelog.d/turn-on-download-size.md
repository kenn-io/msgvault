### Bug fixes

- **Turn on** beside **Search by meaning** no longer downloads optional NVIDIA GPU packs that the size shown in Settings left out. To add them, run `msgvault setup providers --local-embeddings` while no local embedding server is running; it shows the download size and asks first. If another app recorded an embedding server for MsgVault and you have no provider configured, **Turn on** now uses that server on SQLite archives and leaves your saved settings unchanged.
