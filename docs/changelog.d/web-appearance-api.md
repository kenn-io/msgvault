### Upgrade notes

- Upgrade the msgvault server and its clients together. The API version moves to 9.0.0, so an older `msgvault` command line or terminal UI refuses to connect to an upgraded server, and an upgraded one refuses an older server.
- Stop sending `web.theme` and `web.density` to `PATCH /api/v1/settings`. The settings API no longer returns these keys and rejects updates that include either one with HTTP 400.
