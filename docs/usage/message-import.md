---
last_edited: "2026-12-12"
title: Messages from Any Source
description: Archive messages from a source msgvault has no connector for, such as feed items or tool notifications, over HTTP or from a JSON Lines file.
---

Archive messages from sources that msgvault does not have a built-in connector
for, such as feed items, notifications from internal tools, or messages from
another app, alongside your mail and chats. Write a small script to send each
message to the daemon, and msgvault keeps it searchable after the source
deletes it. For RSS, Atom, and JSON feeds, you do not need a script. msgvault
can [follow them](feeds.md) directly.

## Import a message

To import messages over HTTP:

1. Configure an API key.
2. Start `msgvault serve`.
3. Send one message per request to `POST /api/v1/import/message`:

    ```bash
    curl http://localhost:8080/api/v1/import/message \
      -H "Authorization: Bearer your-secret-key" \
      -H "Content-Type: application/json" \
      --data '{
        "source": {
          "identifier": "feeds",
          "display_name": "Feeds",
          "account_email": "you@example.com"
        },
        "message": {
          "external_id": "entry-12345",
          "message_type": "feed_item",
          "conversation": {"external_id": "https://example.com/releases.atom", "title": "Example Project releases"},
          "sender": {"name": "Example Project", "url": "https://example.com"},
          "title": "Example Project 1.2.0",
          "url": "https://example.com/releases/1.2.0",
          "sent_at": "2026-11-07T10:00:00-05:00",
          "body_markdown": "## Changes\n\n- Faster sync."
        }
      }'
    ```

The first import returns `201` with status `created`. If you send the same
`source.identifier` and `message.external_id` again, the API returns `200` with
status `updated`. Retrying an unchanged message writes nothing, while sending a
changed message replaces the archived copy instead of adding a second one. Keep
both identifiers stable in your source. For the full request and response
contract, see the [API reference](../api-server.md#post-apiv1importmessage).

Set `source.account_email` to identify yourself. msgvault records it as a
confirmed identity for the source, so messages whose sender has that address
count as sent by you. These sources update on demand. Run your script again to
add or update messages instead of using **Sync now** or a schedule.

## Track a shipment

Give each package a conversation, even when several boxes share one order
number. Give the current delivery its own stable message ID. Update that
message when the status or expected date changes. Send each carrier scan as
a separate message with its own ID in the same conversation. That keeps
earlier scans available and lets a delivery appear before its first scan.

For example, send this request to the [message import endpoint](../api-server.md#post-apiv1importmessage).

```json
{
  "source": {"identifier": "dispatch", "account_email": "you@example.com"},
  "message": {
    "external_id": "delivery/box-1",
    "message_type": "parcel_delivery",
    "conversation": {"external_id": "box-1", "title": "Order A-42"},
    "sender": {"name": "Example Express"},
    "title": "Box 1 is on its way",
    "sent_at": "2026-12-12T10:00:00-05:00",
    "records": [{
      "type": "ParcelDelivery",
      "fields": {
        "carrier": "Example Express",
        "tracking_number": "001234",
        "order_number": "A-42",
        "status": "in_transit",
        "expected_arrival_before": "2026-12-18"
      }
    }]
  }
}
```

Read the message with [`get_message_records`](chat.md) or query
[`message_records`](querying.md) after the cache refreshes. Each row is
one claim. The importer decides which observations belong to the same
package. A delivery scan alone cannot confirm who received it.

### Transactional records

An optional `message.records` array accepts up to 20 records. Supply a
`type` and at least one field from its row below. Each value is a nonempty
string of at most 512 characters. Use an ISO date or RFC 3339 timestamp
for dates, an ISO 4217 currency code for currency, and a decimal string
with up to 18 integer digits and four fractional digits for amounts.

| Type | Allowed fields |
|---|---|
| `ParcelDelivery` | `tracking_number`, `carrier`, `tracking_url`, `order_number`, `expected_arrival_after`, `expected_arrival_before`, `status` |
| `Order` | `merchant`, `order_number`, `amount`, `currency`, `status`, `starts_at` |
| `Invoice` | `invoice_number`, `merchant`, `amount`, `currency`, `payment_due_date`, `status` |
| `FlightReservation` | `confirmation_code`, `status`, `flight_number`, `carrier`, `starts_at`, `ends_at`, `origin`, `destination` |
| `LodgingReservation` | `confirmation_code`, `status`, `merchant`, `starts_at`, `ends_at` |
| `EventReservation` | `confirmation_code`, `status`, `merchant`, `starts_at`, `ends_at`, `location` |

An invalid record rejects the whole message and leaves the previous copy
intact. A replacement without records withdraws the earlier imported claims.
Imported records are withheld from `get_message_records` and `message_records`
when a message body reaches the 1 MiB verification limit.
Explicit records take precedence over HTML markup. Fields under
`message.metadata` stay separate. msgvault derives trust and origin itself.

### Link messages

Add `message.related` to the imported message. Each entry names either a
mail Message-ID (with or without angle brackets) or another import by
its source identifier and external ID.

```json
{
  "related": [
    {"rfc822_message_id": "confirmation@example.org"},
    {"source_identifier": "store", "external_id": "dispatch-42"}
  ]
}
```

For a split order, link each package to the same confirmation. Open the
confirmation to see both packages. The messages keep their own threads.
References resolve in both directions, even
if the other message arrives later. Replacing the list changes the links
declared by this message. Omitting it clears those declarations.

Message detail and `get_message` expose `linked_message_ids` for the copies
visible to the reader. Missing or inaccessible messages contribute no IDs. A hidden
or removed copy resolves only when a visible message has the same Message-ID.
A source and external ID reference does not follow a message to another source.
A link records the importer's claim and does not authenticate a sender.

## Import a file of messages

To import many messages at once, such as the history of a chat log, write one
request body per line to a file and run on the daemon host:

```bash
msgvault import-messages messages.jsonl
```

Each line is stored exactly as the API stores that request, so you can mix
both, and re-running a file writes nothing for unchanged messages. The file
may hold several sources. msgvault sets up each source and records one sync
run for it, instead of one per message. A malformed or invalid line is
reported with its line number and skipped. The other lines are imported, and
the command exits with an error.

A line can also list local files to store with its message:

```text
{"source": {...}, "message": {...}, "attachments": [{"path": "files/photo.jpg", "id": "F0123"}]}
```

| Field | Meaning |
|---|---|
| `path` | The file, relative to the attachments root, or absolute and inside it |
| `filename` | Attachment name; defaults to the file's name |
| `mime_type` | Defaults to the type of the name's extension |
| `id` | A stable name for the file within its message, such as the source's file ID; at most 256 characters |

Importing a file again with the same `id` replaces that attachment. Without an
`id`, a changed file is added beside the earlier one. Attachments are never
removed. A file that cannot be read is reported, and its message is still
stored.

Files are read only from the attachments root: the directory that holds the
messages file, or another one you name with `--attachments-root`. A line that
names a file outside that directory is invalid and is skipped, and a symlink
inside it that leads outside is not followed. A messages file you got from
someone else therefore cannot copy other files on your machine into the
archive.

## Group messages into conversations

Use `message.conversation.external_id` to group related messages, such as items
from a single feed. Messages in the same source with the same conversation ID
share a conversation, using `title` as its name in msgvault. If a later message
omits `title`, the conversation keeps its current name. If a replacement
message names a different conversation, msgvault moves the message there.

## Choose a message type

You can choose your own value for `message.message_type`. Start with a
lowercase letter and use only lowercase letters, digits, and underscores, for
example `feed_item`. You can filter on custom types the same way you filter on
built-in types:

```bash
msgvault search "release" --message-type feed_item
msgvault search "message_type:feed_item release"
msgvault export-messages --start 2026-11-01T00:00:00Z --end 2026-12-01T00:00:00Z --message-type feed_item
```

## How senders become people

Include at least one field in `message.sender`. msgvault checks the fields in
the following order and uses the first one present to determine which
participant sent the message:

| Field | Participant |
|---|---|
| `email` | The participant for that address, shared with mail and every other source |
| `phone` | The participant for that number; it must be international (`+` or `00`) and is stored in E.164 form |
| `id` | One participant per `id` within this import source |
| `url` | One participant per site, shared by every import source |
| `name` | One participant per name within this import source |

If the participant does not have a display name yet, msgvault uses `name`.
Because `id` and `name` are meaningful only inside their own source, sending
the same `id` from two sources creates two different senders.

## What gets stored

- Include a `title` or a body, and send at most one of `body_markdown`,
  `body_html`, or `body_text`.
- msgvault stores Markdown as plain text. For HTML, it keeps the original HTML
  and also stores a plain-text form for search and previews.
- msgvault appends the message `url` to the end of the stored body, so readers
  can open the original and search can find it.
- Format `sent_at` using RFC 3339 with an explicit offset.
- Put any custom fields from your source under `message.metadata`. The API
  rejects unknown fields elsewhere, and each request is limited to 16 MiB.
- All text, including metadata, must be valid UTF-8 with no NUL characters,
  which PostgreSQL cannot store.
- Keyword search finds a message as soon as the import returns.

## Limitations

- Each HTTP request carries one message.
- The HTTP API does not import attachments. Use `import-messages`, or link to
  them from the body or `url`.
