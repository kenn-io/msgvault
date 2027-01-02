---
last_edited: "2026-12-22"
title: CardDAV Contacts
description: Bring address-book contacts into msgvault, publish profiles, and resolve competing edits.
---

Connect msgvault profiles to an external address book with CardDAV.
You can import contacts, keep subscribed books in sync, and publish selected
people or [everyone on sync](#publish-everyone-on-sync) to your usual contacts app.

msgvault acts as a CardDAV **client**. Each connection uses one account and can
hold several address books, and you can configure multiple independent
connections. Publishing, unpublishing, and choosing the local side of a
conflict can modify that external address book.

## Connect an address book

To test and save a connection in the Web UI, open **Settings → Contacts**, then
select an existing connection or choose **Add connection** for another account.
You can also discover the same accounts from the CLI:

```bash
msgvault add-carddav https://contacts.example.com/dav/ you@example.com
msgvault add-carddav https://work-contacts.example.com/dav/ you@example.com --connection work
msgvault carddav connections
msgvault carddav books --connection work
```

Pass the base URL supplied by your CardDAV service. The command prompts for the
password, or you can pipe the password on standard input. The daemon stores the
credential separately from `config.toml` in its token directory: `carddav.json`
for `default`, or `carddav-connections/<name>/carddav.json` for a named
connection. Saving one connection preserves every other connection. See the
[configuration reference](../configuration.md#carddav) for name rules and
trusted private destinations.

To save a connection without enabling synchronization, add `--disabled`. To run
background sync every 30 minutes, add `--schedule "*/30 * * * *"`. You can also
change connection settings and scheduling in the Web UI.

msgvault supports servers that challenge with HTTP Digest. After the first
challenge, the client sends Digest authentication on later requests without
trying Basic again, while Basic authentication continues to work for servers
that use it. A 401 response with an unsupported or malformed challenge fails as
an authentication error.

### Private servers

If your CardDAV server is reachable only at a private address, the operator can
approve one exact HTTPS origin and pin its address in the daemon's local
`config.toml` before adding the account:

```toml
[carddav]
trusted_origin = "https://contacts.example:8443"
trusted_addresses = ["10.1.2.3"]
```

Use that same origin, including its port, in the account's base URL. Because
the pin replaces DNS for that origin, the container does not need to resolve
the hostname. TLS still checks the certificate against the hostname, and a
failed pin does not fall back to DNS. A trailing `/` in `trusted_origin` is
accepted. If the account uses a different hostname or port, msgvault ignores
the pin for that account and uses normal DNS and destination checks. That
mismatch does not stop daemon startup, and private destinations remain blocked
for that account.

msgvault accepts only private addresses from the
[approved ranges](../configuration.md#carddav); loopback and link-local
addresses remain blocked. The Web UI and account API cannot grant private
network access. After changing this local policy, restart the daemon or test
and save the account again. Keep the config file readable only by the daemon's
operator.

## iCloud Contacts

To connect an iCloud Contacts account, use your Apple Account email and an
app-specific password:

```bash
msgvault add-carddav --icloud you@example.com --schedule "*/30 * * * *"
```

The command prompts for the app-specific password. To connect in the Web UI
instead, enter `https://contacts.icloud.com/` as the server URL with the same
email and password. msgvault discovers Apple's contacts partition and saves
that partition as the connection's credential origin. This bootstrap selects
only HTTPS Apple contacts partitions on port 443; other servers keep
same-origin discovery.

If msgvault previously refused iCloud Contacts as a write target, save the
same account again with `msgvault add-carddav --icloud you@example.com`.
For a named connection, include the same `--connection <name>`. Repeat any
`--schedule` or `--disabled` settings you want to keep. A normal sync does
not refresh saved book permissions.

Saving the same account on the same partition preserves existing book roles.
Run `msgvault carddav books` and [choose a write target](#choose-what-each-book-does)
if needed. For the archive's first connection, msgvault automatically selects
the first eligible book. Adding another connection leaves the write target
unchanged.

Before syncing an iCloud connection, msgvault checks the saved partition. If
that host is unavailable, it rediscovers through Apple's published URL. If
Apple has moved the account, msgvault keeps the saved connection and asks you
to reconnect with `add-carddav --icloud`. Review your address-book choices,
published contacts, and conflicts first; reconnecting replaces the previous
connection and can retire imported contact identities. A failed preflight
returns an error without starting a sync run, so the latest sync-history row
can remain an earlier successful run.

If you previously configured a connection with a partition URL, reconnect it
using `--icloud` to enable partition rediscovery.

## Google Contacts

To connect Google Contacts in the Web UI, select **Google Contacts** under
**Settings → Contacts → Provider**, then enter your Google account email and,
if needed, the name of an OAuth app from `[oauth.apps]`. Google supplies the
discovery URL, and no password is needed. Your contacts account and OAuth app
are independent of your mail accounts. When a stored Google authorization
matches both the account and the selected app, setup reuses it and requests the
combined permissions; otherwise, setup stores separate CardDAV credentials. If
you want Google consent and revocation to stay independent as well, use a
different OAuth client.

1. Configure a Google OAuth client following the
   [OAuth setup guide](../guides/oauth-setup.md), and enable the
   **Google Contacts CardDAV API** in the same Google Cloud project. The Gmail
   and Calendar APIs do not cover contacts; without it,
   **Save CardDAV account** fails during discovery. For Web UI sign-in,
   register the Web UI's root URL, including its trailing slash, as an
   authorized redirect URI in a **Web application** OAuth client (the settings
   form shows the exact URL). Remote Web UIs need HTTPS, while loopback HTTP is
   accepted for local use. In an app window that blocks pop-ups, sign-in
   returns to `http://localhost:8089/callback` instead: register that address
   in a Web application client, or use a Desktop app client, which needs none.
   Here `localhost` means the computer running the msgvault daemon.
2. Click **Connect Google**. A new window opens for Google sign-in. Choose the
   requested account and keep existing permissions checked while granting
   contacts access, then return to settings when the window closes. In an app
   window that blocks pop-ups, Google's consent page opens in your system
   browser instead, and **Open sign-in page** reopens it; settings reports the
   authorization once you approve.
3. Click **Test CardDAV connection**, then click **Save CardDAV account**.
   Review the discovered book's roles before the first sync.

The daemon requests Google's `https://www.googleapis.com/auth/carddav` scope
and `userinfo.email` for account verification, while preserving Google
permissions already recorded in the account's token, including Gmail and
Calendar access. A mail token issued by another app, or with no recorded client
ID, does not block setup and stays untouched. Once a separate CardDAV token
exists, setup keeps using it even if a matching mail token is added later. An
account mismatch, missing permission, or expired callback leaves the saved
token intact. Sign-in expires after ten minutes; to stop waiting sooner, click
**Cancel sign-in**.

For terminal setup, use a Desktop application OAuth client, or register the
[terminal callback](../guides/oauth-setup.md#step-4-create-oauth-client-credentials)
in your Web application client, then run:

```bash
msgvault carddav authorize-google you@example.com
msgvault add-carddav --google you@example.com --schedule "*/30 * * * *"
msgvault sync-carddav
```

`authorize-google` opens the system browser and prints the saved token path. To
print the sign-in URL instead, pass `--no-browser`; the callback still returns
to the machine running the command. Both commands accept `--oauth-app <name>`,
and you should use the same app for authorization and the CardDAV connection.

Web UI authorization stores the token on the daemon, whereas terminal
authorization stores it on the machine running the command. For a remote
daemon, authorize on a browser-equipped machine with the same OAuth client,
then copy the account's JSON token file to the same relative location in the
daemon's token directory while preserving private file permissions. Shared
authorizations use the existing `tokens/<email>.json` file. Separate
authorizations use
`tokens/carddav-google/<SHA-256 of the OAuth app name>/<email>.json`, where the
default app uses the hash of an empty name. The `carddav.json` connection
record references that account and app and does not contain a Google password.
Each named connection has its own binding record, and an account can belong to
only one CardDAV connection even when different OAuth apps authorize it. The
daemon refreshes expired access tokens during requests and saves the refreshed
tokens. If you revoke access, connect Google again to reauthorize.

Google's canonical entry point is
`https://www.googleapis.com/.well-known/carddav`. msgvault discovers the
contact collection from Google's response and uses vCard 3.0 and incremental
sync. To rediscover its URLs, test and save the account again; Google
recommends rediscovery every two to four weeks. See
[Google's CardDAV reference](https://developers.google.com/people/carddav).

## Microsoft contacts

Microsoft 365 and Outlook.com do not support CardDAV. msgvault reads and writes
their contacts through Microsoft Graph instead, with the same roles,
publishing, and conflict review as a CardDAV server. The default **Contacts**
folder is one address book, and each folder inside it is its own address book;
Microsoft Graph does not list contact folders outside **Contacts**. Because
Graph cannot make a delete conditional, an Outlook edit made right before an
unpublish is deleted without a conflict, and the contact stays in Outlook's
Deleted Items.

1. Register a Microsoft app and set its `client_id` by following the
   [Microsoft 365 setup](../guides/oauth-setup.md#microsoft-365-outlook-hotmail).
   Enable **Allow public client flows**, and add the delegated Microsoft Graph
   permission `Contacts.ReadWrite`.
2. In **Settings → Contacts**, set **Provider** to
   **Microsoft 365 or Outlook.com** and enter your **Microsoft account email**.
3. Click **Sign in with Microsoft…**, open the **Microsoft sign-in** link, and
   enter the code shown beside it.
4. Click **Test CardDAV connection**, then click **Save CardDAV account**.
5. Review the roles of each folder under **Address books**, then click
   **Sync now**.

To sign in and save the connection from the terminal instead, run:

```bash
msgvault add-carddav --microsoft you@example.com --schedule "*/30 * * * *"
msgvault carddav books
```

Review the roles of each folder, then run `msgvault sync-carddav`.

`add-carddav --microsoft` opens a browser for Microsoft sign-in, or you can
pass `--headless` to sign in with a device code. To sign in without saving a
connection, run `msgvault carddav authorize-microsoft you@example.com`.

msgvault saves the token as `tokens/mscontacts_<email>.json`, separate from mail
and Teams tokens. Sign-in from Settings saves it on the daemon. The terminal
commands save it on the machine where you run them. If you use them with a
remote daemon, copy that file to the daemon's token directory, preserving
private file permissions, before saving the connection.

Graph stores fewer fields than vCard. msgvault maps names, nickname, email
addresses, phone numbers, organization, job title, postal addresses, a birthday
with a year, notes, and categories, and saves the full vCard of any card it
writes in a hidden property of the contact. After an edit in Outlook, Outlook's
fields win, and the saved vCard restores what Outlook never held: every
property msgvault does not map (such as a website, a photo, an anniversary, a
birthday without a year, or a phonetic name) along with emails, phones, and
addresses past Outlook's limits of three email addresses, two business phones,
two home phones, and three addresses. Fax and pager numbers count toward those
phone limits. A value that stays in its Outlook field keeps its saved form and
labels, while a moved value takes the form Outlook gives it. Because Outlook
holds one display name, name, nickname, title, organization, note, and
birthday, msgvault logs a second one when it publishes the card.

msgvault refuses any card whose vCard exceeds Graph's 4 MB write limit, for
example one with a large photo. A publish, approval, or conflict resolution
names the person in its error. A sync reports a fixed message, while the daemon log names
the person with the warning `CardDAV contact is over Outlook's 4 MB limit` and
its `person_id`. The CLI and Web UI cannot remove stored media yet, so use the
profile API instead: read the profile, note its `ETag` and the `envelope.id` of
each entry in `media` (`byte_size` shows its size), and supersede the entries
you want to drop:

```bash
curl -i -H "Authorization: Bearer $MSGVAULT_API_KEY" \
  http://localhost:8080/api/v1/people/42/profile

curl -X PATCH -H "Authorization: Bearer $MSGVAULT_API_KEY" \
  -H 'If-Match: "person-42-r7"' -H "Content-Type: application/json" \
  -d '{"media": {"supersede": [123]}}' \
  http://localhost:8080/api/v1/people/42/profile
```

The next sync publishes the smaller card. Outlook's contact photo is not
synced.

After any change in a folder, the next sync lists the whole folder again, at
one request per 100 contacts, including each card's saved vCard and its photo.
Graph can omit a large saved vCard from a listing, and reading that contact on
its own costs one more request. Sync stops at 256 MB, so a folder with many
large photos may need fewer published photos. If Outlook returns a published
contact without its saved vCard even when read alone, the sync fails instead of
overwriting the person.

## Choose what each book does

When you discover the archive's first connection, msgvault selects the first
address book that supports creation, updates, and deletion and subscribes to
it. Additional connections start with identity lookup only and leave the global
write target unchanged. All discovered books allow identity lookup initially.
Review these roles before your first sync:

| Role | Effect |
|---|---|
| **Write target** / “Publish here” | The one book that receives published profiles. It must also be subscribed. |
| **Subscribed** / “Sync contacts” | Import unbound cards as profiles and synchronize later contact changes. |
| **Lookup source** | Retain cards for identity lookup without importing every unbound card as a profile. |

You can set roles in the Web UI or from the CLI:

```bash
msgvault carddav books set-role 3 --write-target --subscribed --lookup-source
msgvault carddav books set-role 4 --lookup-source
```

`set-role` replaces **all three roles** for the book, setting omitted flags to
false. Only one book across all connections can be the write target. If
publications, pending writes, or conflicts still depend on a book, msgvault
rejects incompatible role changes until you resolve those dependencies.

An API client can send `expected` with
`PATCH /api/v1/carddav/books/{id}`: the book's current `subscribed` and
`lookup_source` roles and the current `write_target_book_id` (`0` when there
is none). If any of them changed since the client read them, the daemon makes
no change and returns `409 carddav_roles_changed`. This needs API schema
5.59.0 or newer.

### Publish everyone on sync

Books start with the `manual` policy, which publishes only the people you
choose. To publish every eligible saved person to the write target, repeat its
current roles and add `--publish-policy all`:

```bash
msgvault carddav books set-role 3 --write-target --subscribed --lookup-source --publish-policy all
```

**Review what you are sharing first.** The next sync can send hundreds of
profiles, including Private Notes and other details that were only in your
archive. People who already have a card in this book become published too, so
unpublishing them later deletes that card. If your contacts app also shows
another book you import from, people from that book can appear twice.

Each sync first imports changes from the write target, then publishes eligible
people, including anyone saved since the last run. The next sync picks up anyone still waiting.

Sync doesn't add a person when:

- [inferred changes](#review-inferred-changes-before-they-are-exported) on
  their card need review;
- one of their cards, in any book, has an unresolved conflict;
- an imported card might belong to them and still needs
  [identity match review](people.md#review-identity-matches);
- they are linked to a contact group or to several cards in this book.

If you unpublish someone, or delete their card on your phone, later syncs keep
them off that book until you publish them again. This applies to removals made
under `manual` too, but not to other books: if you move the write target and
choose `all` there, sync can publish them to the new book. Older versions kept
no record of removals, so `all` can bring back people you removed before
upgrading. If a deletion conflicts with local edits, choose `keep_remote` to
accept it.

Returning to `manual` stops new publications. People already published keep
syncing until you run `msgvault person unpublish <person-id>`. Moving the write
target resets the old book to `manual`.

### Include public chat handles on published cards

Chat handles are off by default. Run `msgvault carddav books` to check the
book ID and roles. Repeat the book's current roles when you enable handles.
For example, if book 3 is also a lookup source, run

```bash
msgvault carddav books set-role 3 --write-target --subscribed --lookup-source --chat-handles
```

Omit `--lookup-source` if that role is off. Use `--chat-handles=false` with
the same roles to stop sharing handles. Finish pending writes first. Omitting
`--chat-handles` keeps the setting while the book remains the write target.
Removing the role or switching targets clears consent on the former target.
You must opt in again if you switch back. Enabling handles requires both
`--write-target` and `--subscribed`. If either is missing, the command leaves
the book unchanged.

API schema 5.151.0 adds the optional boolean `chat_handles` to
`PATCH /api/v1/carddav/books/{id}` with the same rules. Book responses omit
the field when sharing is off. Use the CLI or API to change this setting.
The Web UI and MCP can still change roles.

On the next publish or sync, msgvault includes current public usernames and
profile links for linked participants with a recorded service. To preview a
card first, run `msgvault person publish <id> --preview`. For chats with room
policies, the observation needs support from a Full room. Email addresses used
as usernames, phone numbers, all-numeric usernames, scoped usernames, internal
IDs, and unclassified accounts stay private, and a display name or provider ID
alone does not qualify.

When a Signal username lacks a service, msgvault uses the service recorded for
the exact Beeper account and user that supplied it, with or without a native
provider ID. Native Discord and Meta imports do not record public handles,
though linked accounts can still supply public handles through Beeper. If a
pending create has no remote card and a handle loses its last Full room,
msgvault discards the stale request, and the next reconciliation uses current
evidence.

On vCard 3 books such as iCloud, usernames use Apple's form, for example
`X-SOCIALPROFILE;type=signal;x-user=alice.01:x-apple:alice.01`, while profile
URLs stay intact, for example
`X-SOCIALPROFILE;type=linkedin:https://profiles.example/alice`. Display in Apple
Contacts is untested. vCard 4 books use `SOCIALPROFILE` with `SERVICE-TYPE`, and
Outlook hides these fields. Curated profiles and `IMPP` entries keep their
existing behavior, and a matching curated contact point suppresses a generated
handle only if the card shows it.

msgvault tracks generated lines locally. Pulling a card back doesn't turn
them into contact points. A later publish can restore a line deleted remotely.
A profile can still appear alongside the generated line if you spelled it
differently in the remote address book or the provider rewrote it.
Simultaneous local and remote edits can still cause a conflict.

## Connect cards to archived identities

After upgrading to a version with participant binding, the next CardDAV sync
binds subscribed contacts to matching archived participants. Email matches ignore
case. Phone matches require `+`, `00`, or a numeric `tel:` phone context before
using the archive's phone normalization. Names never establish
a match. Phone extensions and service-scoped handles are excluded.

If a Beeper participant has no explicit phone number, CardDAV can use the
exact number in an iMessage bridge ID such as
`@_alex_imessagecloud_+12025550100:beeper.com`. The archive must tie the ID
to its original Beeper account and a current iMessage observation from a
Full conversation. Once a card has a profile, even on its first sync,
the embedded number can bind the participant to that profile. It cannot
select an existing profile for a new card.

Changing a conversation to Cold leaves existing memberships in place until
CardDAV checks them again. The next sync or `msgvault carddav bind-participants`
removes automatic memberships that have lost their last supporting match.
Manually confirmed memberships stay in place.

Each match includes that participant's existing identity links. A saved person
can cover several identity clusters; CardDAV does not create new links between
them. Unchanged cards are checked on each sync, so participants arriving later
are picked up too. Lookup-only books do not create bindings.

When a card has no formatted name (`FN`), msgvault uses its structured name
(`N`), or its organization (`ORG`) without the department. `N:Diaz;Ann` becomes
"Ann Diaz", and `ORG:Acme;Sales` becomes "Acme".

Contacts that earlier msgvault versions synced without a name stay unnamed
until their card changes on the server. If you've edited the profile, or the
card was matched to an existing person, name that person yourself.

A new card is attached to an existing person when one of its addresses
belongs to one of that person's participants, under the same matching rules,
instead of becoming a second profile. People already attached to a different
card are not considered. If that person has no name, a card from a subscribed
book also gives them its name, emails, and phone numbers, tracked to the card.
Renaming the person locally takes the name back from the card. If the address
belongs to several people, the card stays unbound and each person becomes a
conflict in
[identity match review](people.md#review-identity-matches) (list them with
`msgvault identity matches list --state conflict`); accepting one names that
person the same way. Acceptance is refused as stale if that person no longer
holds the address or has since been attached to another card. Cards imported
before this rule keep their separate profile; `bind-participants --dry-run`
lists each one as a participant already bound to another person, which you
can then [merge](people.md#merge-duplicate-profiles-and-reverse-a-merge).

Preview or apply the same reconciliation using the retained cards, without
contacting the CardDAV server:

```bash
msgvault carddav bind-participants --dry-run
msgvault carddav bind-participants
msgvault carddav bind-participants --dry-run --json
msgvault person identities 7
```

The report gives `cards_scanned`, `participants_bound`, `participants_unbound`,
and `conflicts`. Counts in a dry run describe its read snapshot; an apply
recomputes them. Sync output and run history report binding conflicts archive-wide
at the time of that run, including conflicts from other connections. After
**Sync now** in **Settings > Contacts** reports conflicts, **Show conflicts**
runs the same dry run and lists them. Conflict details contain participant and person IDs, without
addresses. A shared address claimed by different saved people, or a participant
already bound to another person, is reported without moving it or merging
profiles. Correct the cards or inspect the people and explicitly merge them
with [person merge](people.md#merge-duplicate-profiles-and-reverse-a-merge).
People with active merge history can receive new matching archived identities.
Those bindings stay with the surviving person after a split.

An unresolved CardDAV edit conflict also suspends that card's automatic claims
until you resolve it. Other subscribed cards can still support the same person.

Removing an address or deleting its card releases memberships created by this
feature. Role changes, discovery removal, conflict capture and publication
completion also release unsupported automatic memberships in their transaction.
New bindings after those operations appear on the next sync or explicit
reconciliation. A stale automatic owner is released before another person can
acquire the component on a later pass.

Existing memberships stay manual on upgrade. Promoting an already bound
participant or explicitly linking its identities confirms those memberships as
manual. User-approved identity matches and person merges/splits do the same.
Manual memberships survive card edits and automatic cleanup. System identity
matches and importer deduplication preserve automatic ownership.

To remove only the automatic memberships:

```bash
msgvault carddav bind-participants --undo --dry-run
msgvault carddav bind-participants --undo
```

Undo does not change cards or manual memberships. The next sync can recreate
supported automatic bindings. To keep a binding removed, correct the address in
the source card or remove that card from the subscribed book.

## Sync and publish selected people

To pull changes and reconcile existing publications, run:

```bash
msgvault sync-carddav
```

An unqualified sync runs every configured, enabled connection. To sync one
connection, including a disabled connection for manual repair, run
`msgvault sync-carddav --connection work`. Add `--full` for a full address-book
reconciliation. A failing connection does not stop the others, and partial or
failed aggregate results make the CLI exit nonzero. If no connections are
enabled, an unqualified sync fails as unavailable. While the daemon finishes a
background archive upgrade after startup, CardDAV sync, book role changes,
publication, and conflict resolution pause with HTTP 503
(`carddav_paused_for_upgrade`) until the upgrade completes.

Owner MCP sessions can also inspect CardDAV connections, books, runs, and
conflicts, and approve book-role changes, publication, unpublication, and
conflict resolution when `--allow-carddav-writes` is enabled; see
[MCP CardDAV workflows](chat.md#write-controls).

In the Web UI, Settings shows the selected connection's status, books, and
history, and its sync buttons run that connection. Switching connections clears
unsaved account fields, passwords, and pending test or sign-in results. To see
attributed runs across all connections, open the sidebar status dot's
**Past runs…** menu and filter Kind to **CardDAV sync**. Clicking
**Settings → Overview → Contacts → Sync now** runs an aggregate sync and is
disabled while any CardDAV run is active. Schedules, retry gates, and run
leases are independent per connection.

To publish a person in the Web UI, open their saved profile in **People**,
choose **More actions → Publish to address book**, and turn on
**Publish person to CardDAV**. A contact UID tracks that published person
across syncs, and later profile changes reconcile to the write target. Turning
publication off deletes both the remote card and msgvault's local copy of it
while keeping the local profile. Deleting a published card in the address book
does the same: the next sync unpublishes the person, keeps their profile, and
does not recreate the card.

Publishing the person again creates a new card from the saved msgvault profile
and linked identities. It does **not** restore details that existed only on
the deleted card (such as a birthday, postal address, photo, note, or custom
email/phone labels added on your phone). When the synced card has details
msgvault does not keep in the profile, both the Web UI and
`msgvault person unpublish` list them and ask for confirmation before deleting
the card, so you can export the contact from your address book first.
Non-interactive CLI runs require `--yes`. API callers must pass
`discard_unsaved_details=true` together with `expected_card_etag` matching
`unsaved_card_details_etag` from `GET /api/v1/carddav/publications/{person_id}`
so a concurrent sync that added new details cannot be deleted unseen (requires
API schema 9.1.0 or newer).

The first time you publish a promoted person to a new card, msgvault sends
eligible primary email addresses and international phone numbers from the
participants you linked manually. Turning on publication in the Web UI sends
these addresses without a separate review. To check them first, run
`msgvault person publish 7 --preview` before you publish.

msgvault skips aliases, automatic CardDAV bindings, numbers without a `+` or
`00` international prefix, addresses supported only by excluded conversations,
and addresses saved on or bound to another profile. Saving a profile field
that publishes the same address replaces the participant's entry on the card.
Removing that field later does not restore the entry. A remote edit, even a
change to phone number formatting, can turn the entry into a saved contact
field on sync.

Sync does not add linked identities to existing cards. Unlinking a participant
or excluding a conversation does not retract an address already sent. Remove it
from the remote card to retract it. Unpublishing deletes the remote card and
msgvault's local copy of it. Publishing again creates a new card from the
saved profile and the identities linked at that time, without unsaved
card-only details from the removed card.

When a card uses the person's display name, changing that display name updates
the card on the next publish or sync. A formatted or structured profile name
takes priority over the display label, including a formatted name imported from
an address book. Renaming the display label retires only the inferred profile
name behind that label. Separately saved names remain and keep priority on the
card. Edit that profile name to change the card's name. If another device
removes or blanks the card's name and msgvault would otherwise upload the
display name in its place, sync records a conflict instead.

Cards published by earlier msgvault versions keep the name from their first
upload as a separate formatted-name (`FN`) line. On the next publish or sync,
msgvault replaces that line when it is the card's first plain `FN` line, still
matches the first upload, and was never imported from the address book. Names
with parameters, grouped names, repeated names, and names changed since the
first upload stay on the card.

Publishing writes each phone number saved on the profile as it was entered or
imported. `020 7946 0018` keeps its spaces and leading zero. An imported vCard
3.0 number that contains `;` still loses its spaces when it can be read as a
telephone link, such as `020 7946 0018;ext=5`.

You can run the same publish and unpublish actions from the CLI:

```bash
msgvault person publish 7
msgvault person unpublish 7
msgvault person unpublish 7 --yes   # confirm deleting unsaved card details without a prompt
```

You can create and publish someone you have never messaged in a single command:

```bash
msgvault person create --name "Alex Example" --email alex@example.com --publish
```

This command saves the person locally first, then follows the same publication
path as `person publish`. If publication fails, the local person stays saved
and the command reports their ID. Retry with
`msgvault person publish <person-id>`, or use the preview and approval steps
below when review is required. Without `--publish`, the person stays local until
you publish them or a sync does under the
[`all` policy](#publish-everyone-on-sync). See
[Create a person](people.md#create-a-person) for contact types, duplicate
refusal, and the API and MCP contracts.

For integrations, the publication API exposes these endpoints:

| Request | Effect |
|---|---|
| `GET /api/v1/carddav/publications/{person_id}` | Read publication state, including `unsaved_card_details` and `unsaved_card_details_etag` when the synced card holds details not stored in the profile |
| `POST /api/v1/carddav/publications/{person_id}` | Publish the saved person |
| `GET /api/v1/carddav/publications/{person_id}/preview` | Return the exact vCard the next write would send and its approval token |
| `POST /api/v1/carddav/publications/{person_id}/approve` | Publish with a reviewed `approval_token` |
| `DELETE /api/v1/carddav/publications/{person_id}` | Remove their publication; returns `409` (`carddav_unsaved_card_details`) when unsaved card details would be lost unless `discard_unsaved_details=true` and matching `expected_card_etag` are passed |

Publication state is `unpublished`, `published`, `pending`, or `conflict`. A
`pending` state means the operation has not settled yet; sync recovers pending
work before importing changes. Wait for the final state before assuming a write
or removal has finished.

The exported vCard includes supported contact and profile fields. Private Notes
map to `NOTE`, so review them before publishing. Generated person briefs stay
in the archive and are not included in CardDAV.

### Review inferred changes before they are exported

Profile facts that msgvault inferred from messages or enrichment, rather than
facts you declared, are never exported to the address book until you review the
exact card. Both the first publication and every later reconciliation compare
the inferred facts against the last approved export. When they differ, sync
skips that person, the publication response reports
`inference_review_required: true`, and a plain publish fails with HTTP 409
`carddav_inference_review_required`.

Inferred facts include attributes such as Notes, current employment, names,
contact points, postal addresses, dates, categories, and media such as photos.
Adding, replacing, or removing any of them, including through profile edits,
requires a new review. A merge or split that moves an inferred fact to another
person requires a review of that person's card too.

To review and approve changes, preview the card and then publish with its
token:

```bash
msgvault person publish 7 --preview
msgvault person publish 7 --approve <approval_token>
```

`--preview` prints JSON containing the full `vcard`, an `approval_token`, and
`review_required`. The token binds your approval to that exact card, the
address book, and the current inferred facts. If any of those change before you
approve, the approve request fails with HTTP 409 `carddav_review_stale`; run
the preview again and review the new card. Preview also covers a pending create
that has not settled and a conflict whose `keep_local` side would export
inferred changes. When `kind` is `conflict`, approval records the review
without publishing or resolving the conflict. After approving, run
`msgvault carddav conflicts resolve <conflict_id> keep_local` with the
preview's `conflict_id` to publish the reviewed card. API clients follow
approval with `POST /api/v1/carddav/conflicts/{id}/resolve` and
`{"choice":"keep_local"}`.

The preview route is the only CardDAV response that returns a raw vCard, and it
can include Private Notes. In the Web UI, the person's
**Publish to address book** toggle shows **Review changes** when approval is
required. It shows the contact card and publishes it with **Approve and publish**.

### Recover a connection removed from config

If you remove a connection's config table, its account, books, contacts, and
publications stay in the archive. `msgvault carddav connections` lists the
connection as **orphaned**, and Settings marks the connection as
**configuration missing**. Publishing and unpublishing through that connection
stay unavailable until you restore it, and existing publications can also block
moving the write target to another book.

To recover the connection, restore the original config table, or select the
orphaned connection in Settings and save it with the same server URL and
username. You can also restore it from the CLI:

```bash
msgvault add-carddav https://work-contacts.example.com/dav/ you@example.com --connection work
```

Pass the original connection name (`default` for `[carddav]`). For Google, run
`msgvault add-carddav --google you@example.com --connection work` along with
the original `--oauth-app` if one was selected. Restoring the same identity
reconnects the existing account and books. Settle any pending publications and
conflicts before moving the write target. Adding the account under a different
name is rejected.

### Select connections through the API

| Request | Without `connection` | With `connection` |
|---|---|---|
| `GET /api/v1/carddav/connections` | Summaries of configured and orphaned connections | No selector |
| Account test/save request body | Save or test `default` | Save or test the named connection |
| Status, runs and books query | Aggregate status or all rows | Selected connection |
| Sync request body | All configured enabled connections | One saved connection, including disabled connections |

For example, `POST /api/v1/carddav/sync` with `{"connection":"work"}` selects
one connection. Invalid or unknown selectors return HTTP 400 before changing
state; test and save allow a new valid name. Explicit sync keeps the existing
HTTP error behavior.

An aggregate sync with at least one enabled connection returns HTTP 200 with
`status` (`succeeded`, `partial`, or `failed`) and `connections` outcomes, even
when every connection fails. Consumers must inspect those fields, including
callers using `pkg/client`. This is a breaking change from the single-account
API: omitted-selector sync no longer reports a provider throttle as HTTP 503 or
missing Google authorization as HTTP 502. To keep explicit single-connection
error behavior and to sync a disabled default account manually, send
`{"connection":"default"}`. Each outcome includes safe errors, counts,
connection identity, and the run ID when the request started a run; a busy or
unavailable connection does not create a run.

Publication and conflict routes use global IDs and route network operations to
the persisted owner's connection. Store-only views stay available even when a
connection's credential needs repair.

## Resolve competing edits

When a contact is published back into its source address book, remote edits
update its imported values while preserving values added in msgvault or
imported from other books.

If both msgvault and the address book changed the same card, or if a remote
edit would overwrite another owner's value, msgvault records a conflict for
review. It also records edit/delete conflicts instead of silently choosing a
side. Deleting a card in the address book is a conflict only if msgvault also
changed the person's profile since the last sync, or if the card already has an
unresolved conflict.

```bash
msgvault carddav conflicts list
msgvault carddav conflicts show 18
```

The detail view compares the common base, local profile, and remote card. These
are bounded summaries and do not show every vCard field. To resolve a conflict
in the Web UI, open it in Settings and review the decision. From the CLI,
choose a side explicitly:

```bash
msgvault carddav conflicts resolve 18 keep_local
msgvault carddav conflicts resolve 18 keep_remote
```

`keep_local` applies the local choice to the remote card, and `keep_remote`
accepts the remote choice locally; either choice may represent a deletion. If
the remote state changed again, reload the conflict and review the new
comparison. For contacts with an active publication, a remote choice that would
restore a protected value or cannot be rendered safely leaves the conflict
unresolved, and an unresolved conflict prevents conflicting publication work
from proceeding.

The conflict detail includes `review_revision`, which advances whenever a sync
or retry replaces what the conflict compares. An API client can send it as
`expected_review_revision` with
`POST /api/v1/carddav/conflicts/{id}/resolve`. If the conflict changed since
the client read it, the daemon makes no change and returns
`409 carddav_conflict_stale`. This needs API schema 5.59.0 or newer.

When a conflict's `local` side is a deletion (`deleted`) and the remote card
holds details msgvault does not keep in the profile, the conflict detail also
reports `unsaved_card_details`. Resolving with `keep_local` deletes that remote
card, so the Web UI and `msgvault carddav conflicts resolve <id> keep_local`
list those details and ask for confirmation first. Non-interactive CLI runs
require `--yes`, and API callers must send `discard_unsaved_details: true` with
the matching `expected_review_revision` (requires API schema 9.1.0 or newer).

`DELETE /api/v1/carddav/publications/{person_id}` likewise accepts
`expected_address_book_id`. For a person who hasn't been published yet, naming
the current write target records an exclusion from automatic publication.
For a published person, the daemon deletes the remote contact only if the
named book holds the publication and is still the write target.
If the book doesn't match or isn't the write target, the daemon returns
`409 carddav_publication_changed`, after possibly finishing an earlier pending
publication for that person.

When a card's name comes from the display name, `keep_remote` handles it as
follows:

- If neither side renamed the card, the display name keeps controlling the
  card's name, and later renames still update the card.
- If either side renamed it, `keep_remote` keeps the remote name and rejects a
  local rename. msgvault imports the card's formatted name as a profile name so
  the next sync keeps it, and that imported name takes priority over later
  display-name changes.
- If the remote card has no formatted name and no other profile name would take
  its place, `keep_remote` sets the display name from the card's structured name
  or organization, or clears it when the card has neither. This applies to any
  published card, whatever supplied its earlier name.

Typed local profile names remain protected.

You cannot merge a saved person who has an active CardDAV publication with
another profile. Unpublish both people and settle pending work before the
[merge](/docs/usage/people/#merge-duplicate-profiles-and-reverse-a-merge).
Before unpublishing either person, export any card-only details (such as a
birthday, postal address, photo, or note added on another device) from your
address book: unpublishing deletes those details and publishing the merged
person again will not restore them. Because you unpublished them, later syncs
keep the merged person off that book, even under `all`, until you run
`msgvault person publish <person-id>`. If you split the merge first, both
people stay off the book until you publish each one.
