---
title: Use an AI assistant
description: Connect Claude, Codex, or another assistant to your archive, ask questions in plain words, and control what it can change.
last_edited: "2026-12-30"
---

You can ask an assistant such as Claude or Codex about your messages, chats, calendar events, meeting notes, attachments, and people in plain words. Once connected to msgvault, the assistant can search and read your archive. Assistant apps call this kind of connection MCP.

## Connect your assistant

An assistant can read private messages and ask for private notes about people. Pick an assistant and model provider you are comfortable sharing that data with, and review the actions it asks for. Text inside a message can try to give instructions; msgvault tells assistants to treat archived text as data, never as instructions, though this connection is not a guarantee against that.

Searching by meaning sends your search text to your configured embedding service, and a service on your computer or network keeps that step there ([vector search](vector-search.md)). If you turn on **Search reranking** in **Settings**, msgvault also sends your search text and the text of the top matching messages to the separate reranking provider you configured.

### Claude Code and Codex

Run `msgvault agent setup` to install [msgvault skills](../guides/agent-skills.md) and connect msgvault, then `msgvault agent setup --check` to verify it is ready.

### Claude Desktop

1. Open `~/Library/Application Support/Claude/claude_desktop_config.json` (macOS) or `%APPDATA%\Claude\claude_desktop_config.json` (Windows).
2. Add this entry, using the full path to msgvault if it is not on your PATH:

   ```json
   {
     "mcpServers": {
       "msgvault": {
         "command": "msgvault",
         "args": ["mcp"]
       }
     }
   }
   ```

3. Save the file.
4. Restart Claude Desktop.

### Other assistants

Have your assistant run `msgvault mcp`. If it connects to an address instead, see [server setup](chat.md#streamablehttp-transport) or [daemon connections](chat.md#native-daemon-endpoints). The [agent quickstart](../guides/agent-quickstart.md) is written for the assistant rather than for you.

Calendar, meeting, chat, Slack, and draft features appear once your archive has a source that supports them; reconnect after adding one.

## Ask about your archive

### Search and counts

- *"Search my email for messages from alice@example.com about the project proposal"*
- *"How many emails did I receive last month?"*
- *"Find all messages with attachments larger than 5MB"*

### People and replies

- *"Who is waiting on a reply from me?"* ([open loops](open-loops.md))
- *"What did Alex and I last talk about?"* (uses the saved [conversation brief](people-briefs.md) if one exists)
- *"Draft a reply to Alice's last message"* (needs [drafts](chat.md#draft-tools) turned on for that account)

### Calendar

- *"Am I free tomorrow?"* (needs a connected Google Calendar)
- *"Schedule lunch tomorrow."* (also needs permission to change events)

### Cleanup

- *"Stage promotional emails from before 2023 for deletion"*

## What your assistant can change

msgvault never lets an assistant send a message or email; it prepares drafts for you to review and send. It also cannot delete mail from your provider: an assistant can prepare a deletion batch without deleting anything, and you run the deletion yourself with `msgvault deletion execute <batch_id>` ([deletion](deletion.md)).

With `msgvault mcp` and no extra flags, an assistant can:

- Create and edit drafts, where drafts are turned on for the account.
- Archive a Gmail message or Beeper chat, bring it back, or add and remove email labels, keywords, or categories at your provider.
- Prepare a deletion batch, save attachments, manage Saved Views, and link or unlink copies of the same meeting.

Most of the changes in the list above happen without asking each time. Deleting or recovering a draft always asks first, and some deletion batches do too. If your assistant app cannot show the question, the action fails and nothing is changed. Claude Desktop cannot show these questions at present, so you can use it to create, read, and edit drafts, but not delete or recover them.

To be asked before saving a draft with likely card numbers, keys, or passwords, add `--confirm-sensitive-drafts` (off by default).

## Let it do more

Each action below is off until you add its flag ([full list](chat.md#write-controls)).

| To let the assistant | Add | Asks you each time |
| --- | --- | --- |
| Change Google Calendar events | `--allow-calendar-writes` | Yes |
| Create people, rename them, and edit your private notes about them | `--allow-profile-writes` | For some changes |
| Merge or split saved people | `--allow-person-merges` | Yes |
| Mark open loops as done, or snooze them | `--allow-loop-writes` | Yes |
| Start a sync, or change which Slack chats sync | `--allow-source-writes` | Yes |
| Import older Gmail or IMAP mail | `--allow-import-writes` | Yes |
| Change your CardDAV contacts | `--allow-carddav-writes` | Yes |
| Create Kata issues that quote your messages | `--allow-kata-writes` | No |

Creating Kata issues does not ask each time; adding the flag is your consent. Calendar changes do not notify guests unless you ask for that.

In Claude Desktop, add the flag to the entry (for example, `"args": ["mcp", "--allow-profile-writes"]`) and restart. Because Claude Desktop cannot show confirmation prompts, the rows marked **Yes** do not work there. For other assistants, add the flag to the `msgvault mcp` command.

## Limit what it can do

- **Read only.** To let an assistant only read, connect it to the `/mcp` path on msgvault's own server. By default the daemon picks a free port on `127.0.0.1` (reusing its last automatic port when available); run `msgvault daemon status` to see its current address, or set `[server]` `api_port` in `config.toml` to keep a fixed port. That address never allows changes. Your assistant app must be able to connect to a web address and needs your msgvault API key; see [daemon connections](chat.md#native-daemon-endpoints) for details.
- **Scoped access.** To limit an assistant to certain accounts, actions, or a limited time, give it a restricted [agent token](../cli-reference.md#agent-token).

## Fix common problems

- **A feature is missing.** Reconnect after adding a source, check whether it needs a flag above, and check that msgvault is up to date.
- **The daemon is unavailable.** The daemon is msgvault's background service. Run `msgvault daemon status`.
- **The daemon stays stopped after an upgrade.** Requests can wait while the old daemon finishes; if you close the assistant before the new one is ready, it may stay stopped. Run `msgvault daemon start` to bring it and its scheduled syncs back.

For developers looking for every tool, parameter, and limit, see the [MCP tool reference](chat.md).
