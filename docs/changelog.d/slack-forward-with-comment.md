### Bug fixes

- Slack sync now keeps forwarded messages searchable when the sender adds a comment. Run `msgvault sync-slack --full` to refresh previously archived forwards. Slackdump exports omit the forwarding marker, so `import-slackdump` still keeps only the comment on a forwarded message.
- Open loops now ignores questions in forwarded Slack text, including previously synced forwards without a comment.
