### Bug fixes

- `embeddings optimize` stops with an error when the archive has an embedding with extremely large numbers, instead of writing outside its memory. Search works without the optimized index in this case.
- Views in an imported SQLite file, such as a Signal or WhatsApp backup, can no longer use the vector search functions of msgvault.
