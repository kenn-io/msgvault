### Bug fixes

- `msgvault remove-account` now refuses to remove an account when `deduplicate` hid copies of its mail in another account. It gives you the `msgvault deduplicate --undo` command to run before you try again.
