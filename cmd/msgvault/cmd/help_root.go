package cmd

const rootHelp = `Agents: find the right command with: msgvault cli search "<what you want to do>"

Archive email, chats, and meetings offline. Commands use the local daemon
(started on demand) or config.toml's [remote].url; --local forces local.

Start here:
  msgvault account list --json
  msgvault search 'from:alice@example.com' --json
  msgvault show <id> --json
  msgvault thread show <id> --json
  msgvault export eml <id> -o msg.eml
  msgvault source --help
  msgvault person --help
  msgvault daemon status
  msgvault setup status --json

Output:
  --json writes JSON to stdout (JSONL for export messages).
  Diagnostics, progress, and errors go to stderr. Usage and mapped API errors
  include hint: <next step>, or one JSON line on stderr under --json:
  {"error":{"code":"usage","message":"...","hint":"...","exit_code":2}}

Exit codes:
  0 OK, 1 error (and daemon-proxied subprocess failures), 2 usage, 3 invalid
  value, 4 not found, 5 not initialized, 6 conflict, 7 unavailable/auth,
  75 sync paused, 130 interrupted. See msgvault quickstart.`
