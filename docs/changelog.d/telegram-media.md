### New features

- [Telegram sync can download media](usage/telegram.md#media): photos, files, videos, voice notes, stickers, and shared contacts. Each sync downloads the media of the messages it adds, including the first history download of a chat. Media of messages already in the archive is not downloaded yet. Media download is off by default: set `[telegram] media = true`. `max_media_mb` defaults to 8 MiB, the same as Telegram Desktop export. Pass `--no-media` to skip media for one run.
