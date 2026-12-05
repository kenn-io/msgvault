### Bug fixes

- The Go client (`pkg/client`) no longer drops hybrid search results that include a chat message. A hit with an empty subject, snippet, or sender made the client read the response as an empty full-text result.
