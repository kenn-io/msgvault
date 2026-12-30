### Bug fixes

- `import whatsapp --format text` now imports chat exports that have no comma between the date and time, such as `13/06/2026 21:25 - Maria: oi`, as written by phones set to Portuguese (Brazil). Previously the whole export was refused.
