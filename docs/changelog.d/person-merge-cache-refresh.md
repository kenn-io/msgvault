### Bug fixes

- Person merges, splits, display-name updates, identity links, identity match reviews, and CardDAV participant-binding reconciliations no longer block other writes while the identity cache refreshes. If a refresh takes longer than two seconds, the request returns the committed result with `cache_state: "stale"` and finishes refreshing in the background.
