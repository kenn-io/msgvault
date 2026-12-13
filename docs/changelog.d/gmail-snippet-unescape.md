### Bug fixes

- Unescape HTML entities (such as `&#39;`, `&amp;`, and `&quot;`) in Gmail message snippets once at sync time instead of storing them escaped, and backfill existing Gmail snippets and conversation previews during archive schema upgrade so CLI JSON, MCP, search, and the Web UI show plain text. This one-time migration bumps the archive schema version to 69, so older msgvault binaries refuse the upgraded archive.
