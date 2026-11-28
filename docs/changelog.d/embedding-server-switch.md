### New features

- Move search by meaning and visual search to an embedding server with `msgvault setup providers --embedding-server URL --embedding-model MODEL --embedding-dimensions N`. After one confirmation, setup saves the settings, restarts the daemon, and rebuilds the moved indexes; semantic search is unavailable until they finish. Visual search moves only with `gemini-embedding-2` at 1024 dimensions, and stays on Voyage when Voyage indexes still GIFs. If a step fails, run the same command again.
