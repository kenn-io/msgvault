### New features

- Read person attributes and attribute definitions over MCP, and allow edits with `--allow-attribute-writes`. You approve each previewed change, and the write stops if the current value changes before saving. Upgrade the daemon and any embedded archive readers together; numeric values stored before this release may already have lost their original formatting.
