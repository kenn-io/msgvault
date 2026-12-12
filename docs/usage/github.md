---
title: GitHub activity
---

# Archive GitHub activity

The GitHub source archives issues, pull requests, and discussions your account
has participated in, including their replies and reviews. Each thread remains
followed on later syncs. Authors become GitHub participants that you can
promote to people.

Create a GitHub personal access token with access to the repositories you want
to archive. For a fine-grained token, grant read access to Issues, Pull
requests, and Discussions. Grant the Events user permission (read) to include
private events. For a classic token, use `repo` for private repositories or
`public_repo` for public repositories. Save the token in an owner-only file
and point `token_file` at it, then enable hourly synchronization in
`config.toml`:

```toml
[github]
enabled = true
schedule = "0 * * * *"
token_file = "github-token" # relative to config.toml; or token_env = "NAME"
```

The daemon runs every sync, including `msgvault source github sync`, so it reads
the token itself. Without `token_file` or `token_env`, it reads
`MSGVAULT_GITHUB_TOKEN` from the daemon's environment. A token set only in
the shell that runs the CLI is not sent to the daemon.

Run `msgvault source github sync` for an immediate sync. GitHub's activity feed
keeps at most 300 events for up to 30 days. The first sync finds issue and pull
request threads only within that retained window; discussion discovery uses
GraphQL. Poll at least hourly; a busy account may need a shorter interval.
Events already missing from that feed cannot be recovered by this source. Only
`opened` issue and pull request events discover a thread; closing, labeling,
or merging someone else's thread without writing in it does not.

The source syncs one account: the one the token belongs to. After you switch
to another account's token, the earlier account's threads stay archived but are
no longer synced.

GitHub participants use lowercased logins, matching GitHub notification email.
A renamed account starts a new participant; link them through people curation.
Edits can be reflected when a thread is fetched again. Notifications and
releases are outside this source. Discussion closes have no recorded actor.
Discussion reopens are not recorded because GitHub does not provide their time.
Each sync checks followed issues and pull requests with conditional requests,
and refetches a discussion only when its `updatedAt` changes. An issue or pull
request closed for more than 30 days, or a thread GitHub reports deleted or
inaccessible, is no longer polled; your next activity on it follows it again.
