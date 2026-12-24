### Improvements

- After you upgrade msgvault, an AI assistant that starts `msgvault mcp` connects and lists its tools right away, even while the old daemon is still shutting down. Tool calls wait for the new daemon. Before, the assistant could give up and show no msgvault tools.
