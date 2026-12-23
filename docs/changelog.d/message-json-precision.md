### Bug fixes

- **Message timestamps and types.** Search results and message details now keep fractional seconds in `sent_at` in the HTTP API and CLI JSON. `msgvault search --json`, `msgvault show-message --json`, and `msgvault show-thread --json` also include `message_type` when known.
