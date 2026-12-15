### Improvements

- Set the Telegram sync schedule and chats in **Settings > Sources > Telegram** in the Web UI. Choose chats from the chats msgvault already archived, or click **Refresh chat list** to load the other chats of your Telegram accounts. The settings write `[telegram]` in the daemon's `config.toml`.
- A Telegram broadcast channel that `[telegram] chats` lists now syncs without `channels = true`. `channels` now applies only when `chats` is empty.
