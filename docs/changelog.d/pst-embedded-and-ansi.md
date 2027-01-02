### Bug fixes

- `import-pst` now imports 32-bit ANSI PST files from Outlook 2002 and earlier, decoding 8-bit folder names, message classes, headers, bodies, HTML bodies, recipients, and attachment names using each message's code page instead of skipping every subfolder.
- `import-pst` now extracts email messages attached to PST messages as complete `.eml` (`message/rfc822`) attachments instead of storing the raw 8-byte internal object pointer without a filename, and reports unsupported OLE objects as attachment errors.
