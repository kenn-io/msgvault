### Bug fixes

- In the TUI, drilling down no longer offers a grouping that would replace a filter you've set. Time is still offered inside a year or month, grouped by a shorter period. Previously, opening a second label inside a label replaced the first, so `d` could stage more messages for deletion than the row counted.
- The TUI title now names every drill-down filter that is on, or shows `…` when the line is too narrow for all of them.
- Changing a filter inside a TUI drill-down now updates the message count in the header and the rows you return to with `Esc`.
