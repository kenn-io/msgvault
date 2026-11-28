### New features

- Switch enabled search lanes to an embedding server and rebuild their indexes with `msgvault setup providers`. Text, images, and video use the server's Kit `/embed` route, so the server applies Gemini task prefixes once. Visual search through the server needs `gemini-embedding-2` at 1024 dimensions.
