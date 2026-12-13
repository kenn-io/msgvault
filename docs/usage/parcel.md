---
title: Parcel deliveries
description: Archive recent Parcel deliveries and optionally enroll verified dispatches from one mail source.
---

# Archive Parcel deliveries

Archive tracking updates from your Parcel Premium account. Each delivery has
its own conversation, so separate packages for one order have separate
histories. Sync reads recent deliveries, including packages completed between
polls. The archive keeps the current delivery state and its carrier scans.
When a scan has no time zone, msgvault preserves the carrier's original time
and sorts it by when the archive first saw it.

Save your Parcel API key in an owner-only file. Add your account address and
the file path to `config.toml`:

```toml
[parcel]
account_email = "you@example.com"
api_key_file = "parcel-key"
enabled = true
schedule = "*/30 * * * *"
```

Restart the daemon when you change the scheduled source settings. Run
`msgvault source parcel sync` for an immediate sync. The daemon reads the key
from the configured file or its own environment. Once a source has run, use
the Sources page to inspect its latest sync. Parcel allows 20 reads per hour
and serves a cached view of deliveries. [Configuration](../configuration.md#parcel),
[Parcel read API](https://parcelapp.net/help/api-view-deliveries.html).

The configured account address identifies the archive source. Set it to the
address for the account the key belongs to. When switching accounts with
`api_key_file`, save the new key in a separate file and update `account_email`
and `api_key_file` together before restarting the daemon.

## Find a package and its mail

Search for `message_type:parcel_delivery` to see the latest status of each
package, including ones without scans. `message_type:parcel_event` finds
individual scans. A corrected estimate leaves the scans in place.
Filter [message records](querying.md) by `kind = 'shipment'` and
`basis = 'import'` to find shipments from Parcel and other importers.

With enrollment off, msgvault looks for a single active Gmail, IMAP or
Microsoft Mail account matching the configured address. With enrollment
on, it uses the selected mail source. It searches indexed text for the
tracking number and checks structured ParcelDelivery markup for a matching
number and one of the eight carrier names supported for enrollment
(Australia Post, Canada Post, DHL Express, FedEx, Purolator, Royal Mail,
UPS, and USPS). A single order number and sender can also identify an
order confirmation from that sender. The reader shows [links in both
directions](message-import.md#link-messages).

Automatic matching checks up to 128 search results per term and keeps up to
64 mail references per package. It can miss mail without structured data,
indexed tracking text or a Message-ID. Local links do not send data to Parcel.

## Enroll deliveries from mail

Enrollment starts off. To let msgvault send verified tracking numbers and
carrier codes to Parcel, find the mail source's numeric ID with
`msgvault account list --json`. Set `enroll_from_mail_source_id` under
`[parcel]` and pin the receiving mail server's authentication service ID for
that source in `[[sender_auth.sources]]`. Restart the daemon after editing
the configuration. [Sender authentication setup](../configuration.md#sender-authentication).

Enrollment starts with dispatches received after the first sync with this
setting enabled. Sync checks Parcel's deliveries before submitting candidates
from that mail source. It leaves dispatches that lack a verified sender domain
or an unambiguous carrier and tracking number unenrolled. Mail enrollment
supports Australia Post, Canada Post, DHL Express, FedEx, Purolator, Royal
Mail, UPS, and USPS. The request sends the carrier code, tracking number,
and a fixed description. Parcel allows up to 20 enrollment attempts per day.
[Parcel enrollment API](https://parcelapp.net/help/api-add-delivery.html).

Automatic enrollment requires a structured ParcelDelivery claim and a
matching tracking number in readable text. It checks for later verified
delivery, cancellation or return mail before sending. A merchant link
alone does not identify a package.

The daemon records the mail message ID and a reason when it leaves a
dispatch unresolved. With file logging enabled, read those entries with
`msgvault logs --grep parcel`. [Daemon logs](../cli-reference.md#logs).

Check the delivery in Parcel when it refuses a submission or when a
submission remains unconfirmed. Later polls can confirm it from a matching
delivery. Sync never resends an uncertain request.
Clear `enroll_from_mail_source_id` and restart the daemon to turn
enrollment off.
