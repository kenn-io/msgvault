### Improvements

- Email and local chat reply drafts now flag replies to your own latest message, email you were only copied on, and group messages that did not address you. Use `--strict` to block these drafts or `--override-reply-gates` for an intentional follow-up. The override also lets you save a draft with a warning when the thread check is partial, even with `--strict`.
- Newly imported email now keeps every address when a To, Cc, or From line is repeated; already archived email is unchanged.
