### Bug fixes

- Person merges, splits, display-name updates, identity links, identity match reviews, and CardDAV participant-binding reconciliations now release the daemon operation gate as soon as the write commits and bound how long they wait for the identity cache refresh. When a refresh takes longer than two seconds, the request returns the committed result with `cache_state: "stale"` while the refresh finishes in the background, so concurrent writes and syncs proceed without waiting.
