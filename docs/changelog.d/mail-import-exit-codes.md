### Bug fixes

- MBOX and Apple Mail imports now exit 1 when they report errors. Sources lists up to ten failed Apple Mail paths, and resumed imports count only the current attempt's errors.
- `verify` now exits 1 after printing its report if a sampled message's stored copy is missing, empty, or unreadable.
