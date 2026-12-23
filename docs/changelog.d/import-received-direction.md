### Bug fixes

- Texts and chats you received now count as received after `import-synctech-sms`, `import-messenger`, or `import-imazing-csv`, even if the import stops partway, because the import records your number or `--me` value as you. Pass `--no-default-identity` to skip this. To fix an older archive, run the same import again.
