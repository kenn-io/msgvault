### Bug fixes

- Slack sync now keeps forwarded messages searchable when the sender adds a comment, and marks where forwarded text starts, so open loops ignores questions in it. Run `msgvault sync-slack --full` to refresh previously archived forwards. Slackdump exports omit the forwarding marker, so `import-slackdump` still keeps only the comment on a forwarded message.
