### Bug fixes

- A Facebook or Instagram comment that its author deletes right away no longer
  holds up all later Meta webhook deliveries for an hour. The daemon skips it two
  minutes after the delivery arrived.
- Syncing Facebook posts, comments and inbox messages no longer fails on a page of
  very long texts. msgvault reads it in smaller parts.
