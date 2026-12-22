### Bug fixes

- SMS Backup & Restore imports now keep emoji that the backup writes as two numeric codes (`&#55357;&#56832;` for 😀) instead of showing `��`. To repair messages already archived that way, run `import-synctech-sms` again on the same backup file; it fixes them in place without adding duplicates. If a backup holds only half of an emoji's code, that character still shows as `�`, and the import summary counts how many it found.
