### Bug fixes

- **Message timestamps and types.** Search results and message details now keep fractional seconds in `sent_at` in the HTTP API and CLI JSON. `msgvault search --json` and `msgvault show-message --json` also include `message_type` when known.
