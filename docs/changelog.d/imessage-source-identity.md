### Bug fixes

- `import-imessage` now verifies that `chat.db` matches the archived source and stops before writing if a rebuilt or different database reuses row IDs under different message GUIDs.
