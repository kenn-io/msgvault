### Bug fixes

- `import tiktok` now skips the hidden `._*` files that macOS writes beside your files on exFAT drives and inside ZIP files. Before, one of these files stopped the import with an `invalid character` or `unrecognized TXT record header` error.
