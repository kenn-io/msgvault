### Bug fixes

- Discord messages now archive forwarded text under a `Forwarded message` line, Text Display notices, and the links on embed titles, so you can read, search, and export them. Exported links also keep parenthesized parts, such as `https://example.org/Title_(film)`. Run `msgvault sync-discord <guild-id> --full` to fill in older messages.
