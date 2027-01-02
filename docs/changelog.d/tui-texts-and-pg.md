### Bug fixes

- TUI Texts mode now works on PostgreSQL archives instead of reporting "No conversations", using dialect-aware time truncation, full-text search, and snapshot queries.
- TUI Texts timelines now load additional pages past the first 500 messages as you scroll or press `End` in ascending or descending order, and display non-empty message subjects when they add information not already at the start of the body.
- TUI Texts Contacts now gives participants without a phone number or email address their own rows by name or username instead of merging them into an unnamed row, and Texts Sources and Conversations now display each source's configured display name (such as `Beeper Signal` or `Beeper WhatsApp`) instead of collapsing networks under `beeper`.
