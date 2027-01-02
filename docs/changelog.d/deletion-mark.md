### New features

- **Mark messages deleted at the source without immediate compaction.** `msgvault deletion mark --ids <ids>` (with `--undo`) hides archived messages from search immediately so a later `msgvault gc` purges them in one pass. `msgvault deletion mark-missing <file> --source-id <id>` marks messages absent from a complete Message-ID listing of a Maildir, mbox, EML, or Apple Mail source (and unmarks listed ones), with `--dry-run` preview and a default `--max-fraction` safety limit of `0.02`.
