### Bug fixes

- If you remove a Gmail label from a message and then delete the label in Gmail, the next sync now takes it off the archived message, unless another label has taken its name by then. To clear labels left behind by earlier syncs, run `msgvault sync-full <email> --refresh-labels`.
