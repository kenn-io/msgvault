### Bug fixes

- Exported attachments no longer keep a leading dot in their name. A file named `.zshenv` is saved as `_zshenv`, so exporting to your home folder cannot change how your shell or other tools start.
- Control and text-direction characters in attachment names become underscores, so a file manager shows the real extension.
- `export-attachment`, `export-attachments`, ZIP exports, and the MCP `export_attachment` tool now mark files as downloaded on macOS and Windows, as opening an attachment in the terminal UI already did.
- The MCP `export_attachment` tool no longer creates a file next to the chosen folder when an attachment is named `..`.
