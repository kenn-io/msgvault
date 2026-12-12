### Improvements

- The built-in search-by-meaning server now uses Granite 30M. Standard built-in Nomic setups migrate automatically at startup while their existing index keeps serving searches. Custom and remote providers stay unchanged. For very long messages, meaning search indexes roughly the first 31,000 characters; keyword search still finds the rest.
