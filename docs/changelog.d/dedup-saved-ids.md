### Bug fixes

- Saved message and attachment IDs stop working when deduplication hides a copy. Undo restores access through the same IDs.
- A numeric ID that belongs to a hidden duplicate now returns an error in `show`, `show-thread`, `export-eml`, and `export-attachments`. `show-thread` and `export-eml` could open another message whose provider ID was the same number.
