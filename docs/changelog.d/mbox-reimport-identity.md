### Bug fixes

- Reimporting reordered or extended MBOX exports adds only new messages, and identical copies (same MIME bytes) import once. Interrupted imports restart from the beginning when the export changes or a different file is selected.
