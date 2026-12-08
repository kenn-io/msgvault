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
`public_repo` for public repositories. Give the daemon the
token in `MSGVAULT_GITHUB_TOKEN`. Enable hourly synchronization in
`config.toml`:

```toml
[github]
enabled = true
schedule = "0 * * * *"
```

Run `msgvault source github sync` for an immediate sync. GitHub's activity feed
keeps at most 300 events for up to 90 days. The first sync finds issue and pull
request threads only within that retained window; discussion discovery uses
GraphQL. Poll at least hourly; a busy account may need a shorter interval.
Events already missing from that feed cannot be recovered by this source. Only
`opened` issue and pull request events discover a thread; closing, labeling,
or merging someone else's thread without writing in it does not.

GitHub participants use lowercased logins, matching GitHub notification email.
A renamed account starts a new participant; link them through people curation.
Edits can be reflected when a thread is fetched again. Notifications and
releases are outside this source. Discussion close and reopen events have no
recorded actor. A second reopen of the same discussion is not recorded as a
separate event; the reopen timestamp reflects its latest observed update.
Closed threads remain followed, so polling costs grow with the number of followed threads.
