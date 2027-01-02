### Bug fixes

- **Telegram rich messages, outgoing attribution, reactions, checklists, and edit media.** `sync-telegram` now extracts searchable plain text from Telegram rich-message blocks and preserves Telegram's `out` flag for anonymous admin and own-channel posts. `import-telegram` now imports `reactions` (`recent` actors), renders checklists (`todo_list`) and invoices (`invoice_information`) into message text, skips empty giveaways, accepts new media slots introduced by current edits while preserving archived bytes, and rejects obsolete files from unedited or older exports.
