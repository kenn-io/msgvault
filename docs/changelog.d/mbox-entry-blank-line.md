### Bug fixes

- `msgvault deduplicate --content-hash` now matches mail imported from an mbox file with the same mail from a Maildir or `.eml` file, including mail you already imported. New mbox imports no longer store the blank line that ends each entry in the file, so exported `.eml` files don't have it either. Importing a file again still adds only new mail.
