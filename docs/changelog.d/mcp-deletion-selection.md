### New features

- Owner MCP clients can stage exactly the messages they reviewed: `explore_deletion_selection` returns native rows and the selection inputs, and `stage_deletion` accepts that `selection`. Before staging, the client must confirm a prompt showing the query, filters, mode, selected rows, exclusions, counts, and sample message IDs. Staging still writes only a local manifest. Requires a daemon that advertises selection staging and an MCP session with writes enabled, over stdio or HTTP protocol `2026-07-28` or newer.
