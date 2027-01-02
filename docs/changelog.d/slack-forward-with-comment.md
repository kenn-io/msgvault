### Bug fixes

- Slack sync now keeps the forwarded text searchable when a person forwards a message with a comment, and marks where it starts, so open loops ignores questions in it. Run `msgvault sync-slack --full` to refresh previously archived forwards. Slackdump exports omit the forwarding marker, so `import-slackdump` still keeps only the comment on a forwarded message.
- People sweeps and person briefs no longer read text a person forwarded with a comment in Slack, Discord, or Teams as that person's own words. They use only the comment above the `---------- Forwarded message ----------` line. A Slack message forwarded without a comment has no such line yet, so its text still counts as the person's own.
