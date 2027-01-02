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

## Create a person from a GitHub profile

To create a person from someone's public GitHub profile, run
`msgvault person create --github <login>`. The command binds the person to the
`github` participant for the lowercase login, creating that participant if the
archive has none. Existing and future threads and notification mail for that
participant belong to the new person.

The lookup uses the daemon's GitHub token, configured as above (`token_file`,
`token_env`, or `MSGVAULT_GITHUB_TOKEN` in the daemon's environment). It works
even with `[github] enabled` off and leaves scheduled sync settings unchanged.
GitHub returns the public email only to an authenticated request. Without the
token, the lookup fails and sends nothing. Organization accounts are refused.

msgvault adds the profile's name, company, blog, and public email as unapproved
GitHub-sourced card values that cite `https://github.com/<login>`:

- **Name.** If the profile has no name, msgvault uses an observed name from the
  login's linked participants, or falls back to the login.
- **Public email.** If another person's card or an unlinked participant already
  holds the email, msgvault reports it and leaves it out. That email stays with
  its current holder, unlinked and unmerged.
- **Blog.** A bare domain gets `https://`. A blog with another scheme, or one
  that is not a valid address, is left out.
- **Company.** The company appears on the proposed card for approval. It reuses
  a matching organization, or creates one when none matches,
  [as `--org` does](people.md#create-a-person). If several organizations match
  and `--org` could not pick one, the company is left out; add it with
  `msgvault employment add --person <id> --organization <id>`.

To export these values to your configured
[CardDAV write target](people-carddav.md#sync-and-publish-selected-people), run
`msgvault person publish <id> --preview` and then
`msgvault person publish <id> --approve <token>` with the preview's approval
token. See the [CLI reference](../cli-reference.md#person).

After an account is renamed, `--github <new login>` creates a second person;
join the two with `msgvault person merge`.
