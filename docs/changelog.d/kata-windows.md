### Bug fixes

- On Windows, msgvault can now find Kata running on the same computer. In Settings, turn on **Kata tasks and agendas**, leave **Address** blank, save, and restart msgvault. Leave the API key blank, and clear any made-up key you saved, unless Kata uses auth tokens.
- msgvault no longer reports a newer Kata as incompatible because its responses include extra fields.
- Settings no longer saves an HTTP address for Kata or a task service without the API key it needs. It says what to do instead.
