### Upgrade notes

- Stop sending `web.theme` and `web.density` to `PATCH /api/v1/settings`. The settings API no longer returns these keys and rejects updates that include either one with HTTP 400.
