### Bug fixes

- The [message change feed](api-server.md#get-apiv1messageschanges) now returns
  `400 invalid_query` when a poll's query string is malformed. It used to drop
  the damaged part, so a broken `cursor` could restart the feed from the
  beginning of the archive.
