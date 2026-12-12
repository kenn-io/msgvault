### Bug fixes

- Search now supports Gmail-like `-` negation for free-text terms (`-word`, `-"phrase"`) and filter operators (`-label:`, `-from:`, `-to:`, `-subject:`, `-has:attachment`, date/size/type/account filters, and others) across CLI, HTTP API, Explore, MCP, TUI, and vector/hybrid search, instead of silently treating `-op:value` as text or matching `-word` positively.
