### New features

- With [Kata enabled](usage/open-loops.md#file-obligations-in-kata), `msgvault loops agenda` files an open reply loop or cited promise as a Kata issue that quotes and links its source message and names the person and conversation. A follow-up nests under the earlier open issue. Set `auto_agenda = true` in `[integrations.kata]` to file open obligations each hour, starting with your existing backlog. Set `public_url` in `[server]` when the daemon listens on every interface so these issues link to their messages.
