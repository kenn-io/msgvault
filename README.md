<p align="center">
  <img src=".github/assets/msgvault-mark.svg" width="160" height="160" alt="msgvault logo">
</p>

<h1 align="center">msgvault</h1>

<p align="center">
  <a href="https://go.dev"><img src="https://img.shields.io/badge/Go-1.27.5+-00ADD8?logo=go" alt="Go 1.27.5+"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-MIT-yellow.svg" alt="License: MIT"></a>
  <a href="https://msgvault.io"><img src="https://img.shields.io/badge/Docs-msgvault.io-blue" alt="Docs"></a>
  <a href="https://discord.gg/fDnmxB8Wkq"><img src="https://img.shields.io/badge/Discord-Join-5865F2?logo=discord&amp;logoColor=white" alt="Discord"></a>
</p>

<p align="center">
  <a href="https://msgvault.io/docs/">Documentation</a> ·
  <a href="https://msgvault.io/docs/setup/">Setup Guide</a> ·
  <a href="https://msgvault.io/docs/usage/tui/">Interactive TUI</a>
</p>

**Keep your communications and relationships in an archive you own.**

msgvault is a local-first, open-source archive for email, chat, meetings,
calendars, and contacts. Keep your history on your own hardware, find messages
and files, and connect the addresses and handles that belong to the same person.
Use the browser, terminal, CLI, HTTP API, or an AI assistant through MCP.

<p align="center">
  <img src="https://msgvault.io/docs/assets/generated/web/people-dark-comfortable.png" alt="The msgvault Web UI showing a list of people, the selected person's activity calendar, and their messages.">
</p>

> **Alpha software.** APIs, storage format, and CLI flags may change. Back up
> your data. This README follows current `main`; see the
> [0.28.0 changelog](docs/changelog.md#0280) for features and upgrade steps.

## What you can do

- **Bring your history together.** Sync mail, chat, calendars, meeting notes,
  contacts, social comments, and feeds, or import local exports. Send anything
  else through the [import API](docs/usage/message-import.md). See the
  [source guide](docs/guides/sources.md).
- **Find the message or file you need.** Search by sender, date, mailing list,
  or words. Optionally turn on search by meaning from Settings, and search
  attached documents and images through Docbank.
- **Keep track of people.** Connect identities, curate profiles and relationships,
  browse contact activity, see [who is waiting on a reply](docs/usage/open-loops.md),
  and sync contacts with CardDAV. Optional profile
  automation and conversation briefs require separate consent.
- **Explore the archive.** Group messages by people, domains, time, source, and
  type in the [Web UI](docs/web-ui.md) or [TUI](docs/usage/tui.md). Save useful
  views and monitor background work.
- **Use your own tools.** Query with SQL, export messages and attachments, or
  connect an [AI assistant](docs/usage/ai-assistant.md).
- **Preserve and maintain it.** Deduplicate copies, back up the archive, and
  review staged mail deletions before explicitly removing messages upstream.
  Remote deletion preserves archived messages and attachments.

Keyword search and analytics read your archive without contacting its source
services. Sync needs access to those services. Optional model and enrichment
features send selected data to the endpoints you configure; local embedding
servers are also supported. See [recommended configuration](docs/usage/recommended-configuration.md)
for the choices and consent steps.

## Installation

**macOS / Linux:**
```bash
curl -fsSL https://msgvault.io/install.sh | bash
```

**macOS via Homebrew**
```bash
brew install msgvault
```

**Windows (PowerShell):**
```powershell
powershell -ExecutionPolicy ByPass -c "irm https://msgvault.io/install.ps1 | iex"
```

**Python ([PyPI](https://pypi.org/project/msgvault/)):**
```bash
uv tool install msgvault   # or: pip install msgvault
```

The install script detects your OS and architecture, downloads the latest release from [GitHub Releases](https://github.com/kenn-io/msgvault/releases), verifies the SHA-256 checksum, and installs the binary. You can review the script ([bash](https://msgvault.io/install.sh), [PowerShell](https://msgvault.io/install.ps1)) before running, or download a release binary directly from GitHub.

Direct downloads include DuckDB, SQLite, and the Web UI; no developer tools or
separate DuckDB installation are needed. See the setup guide for
[native runtime requirements](docs/setup.md#runtime-requirements) and
[vendoring a pinned executable](docs/setup.md#vendor-a-pinned-binary).

To build from source on macOS or Linux instead (requires **Go 1.27.5+**, **Bun
1.4.4+**, **Node.js 22.23.4+ on 22.x, 24.22.1+ on 24.x, or 26.12.1+**, and a C/C++
compiler for CGO and to statically link DuckDB; on Debian/Ubuntu also install
`libsqlite3-dev` for the `sqlite3.h` header used by the default `sqlite_vec`
build):

```bash
git clone https://github.com/kenn-io/msgvault.git
cd msgvault
make install
```

**Conda-Forge:**

You can install msgvault [from conda-forge](https://prefix.dev/channels/conda-forge/packages/msgvault) using Pixi or Conda:

```bash
pixi global install msgvault
conda install -c conda-forge msgvault
```

msgvault works on its own, and even better with the Kenn app, which is free and
adds session history, persistent tasks, and background commit review to your
coding agents. [Join the private beta](https://kenn.io/#waitlist).

## Quick Start

For Gmail, first create an OAuth credential with the
[OAuth setup guide](docs/guides/oauth-setup.md). Then archive a small first batch:

```bash
msgvault init-db
msgvault add-account you@gmail.com
msgvault sync-full you@gmail.com --limit 100
msgvault daemon restart
```

Open the URL printed by `msgvault daemon restart` in your browser. For foreground
operation, see the [setup guide](docs/setup.md#open-the-web-ui). The release binary
includes the browser application; it needs no separate Node or Bun installation
at runtime. Use `msgvault tui` for the terminal interface.

For another provider or a local export, start with
[choosing a source](docs/guides/sources.md). Google credentials are needed only
for Google-backed sources. The [setup guide](docs/setup.md) covers installation,
first sync, and running on your own server.

## Find your next step

| I want to… | Read |
|---|---|
| Understand the product | [Product overview](https://msgvault.io/) and [archive lifecycle](https://msgvault.io/guide/) |
| Upgrade an existing archive | [Changelog and upgrade notes](https://github.com/kenn-io/msgvault/releases/latest) |
| Find messages by words or meaning, read threads, and locate attachments | [Searching](docs/usage/searching.md) and [Docbank document search](https://msgvault.io/docs/configuration/#search-document-text-through-docbank) |
| Maintain contacts and relationships | [People and profiles](docs/usage/people.md) |
| Import local text-message history | [Text message imports](docs/usage/text-messages.md) |
| Configure optional AI features | [Recommended configuration](docs/usage/recommended-configuration.md) |
| Run msgvault on a server | [Remote deployment](docs/guides/remote-deployment.md) |
| Back up or free mailbox space | [Backup](docs/usage/backup.md) and [deleting email](docs/usage/deletion.md) |
| Look up a command or setting | [CLI reference](docs/cli-reference.md) and [configuration](docs/configuration.md) |
| Build or contribute | [Development](docs/development.md) and [agent guide](AGENTS.md) |

## Community

Join the [msgvault Discord](https://discord.gg/fDnmxB8Wkq),
[report an issue](https://github.com/kenn-io/msgvault/issues), or read the
[full documentation](https://msgvault.io/docs/).

## Contributing

We welcome bug reports and feature requests from everyone. To protect our users'
security, we accept pull requests only from trusted collaborators, so please do
not send unsolicited ones. See [CONTRIBUTING.md](CONTRIBUTING.md) for how to
report a problem, request a feature, or become a collaborator.

## License

[MIT](LICENSE)
