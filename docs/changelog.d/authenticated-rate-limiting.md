### Improvements

- Authenticated API callers (owner API key, remote client key, agent grant, and browser session) now use per-credential rate-limit buckets (default 100 req/s, burst 200) instead of sharing the 10 req/s per-IP unauthenticated bucket, configurable under `[server]` (`rate_limit_rps`, `rate_limit_burst`, `auth_rate_limit_rps`, `auth_rate_limit_burst`). Unauthenticated requests, failed credentials, and session logins keep the strict per-IP limiter.
- Change feed, media search, and visual coverage scan guards now key per-caller limits on the authenticated credential and enforce server-wide concurrency caps with brief queue waits.
- The daemon HTTP client now honors `Retry-After` on HTTP `429` across all replayable requests instead of only `GetCLIMessage` and recorder imports.
