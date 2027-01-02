### Bug fixes

- If you remove a Gmail label from a message and then delete the label in Gmail, the next sync now takes it off the archived message, including when another Gmail label has taken its name. Recreated Gmail labels no longer inherit archived mail from the deleted label during sync or `msgvault message-tags`. To clear labels left behind by earlier syncs, run `msgvault sync-full <email> --refresh-labels`.
