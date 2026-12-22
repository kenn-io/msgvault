### Bug fixes

- Retry a Microsoft Teams channel reply link that fails to save. Before, the sync moved past the reply, so later syncs could skip it. With a participant limit on, a reply to your message could then fail to keep a quiet channel in default search.
