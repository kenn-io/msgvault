### Bug fixes

- Email sent as base64 now keeps its body when a mailing list added a plain-text footer after it. Previously, the body was empty or ended in garbled characters. Archived mail is corrected on the next sync or with `msgvault repair derived`.
