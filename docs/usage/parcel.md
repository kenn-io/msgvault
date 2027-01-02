---
title: Parcel deliveries
---

# Archive Parcel deliveries

The Parcel source reads recent deliveries and archives each carrier scan and the current delivery status. It links dispatch emails that contain the full tracking number to the delivery status and each scan. The number matches as Parcel returns it or without spaces; other spacing may not match. Messages written by a newer version that cannot be safely updated are left alone and reported. Parcel Premium and an API key are required.

Save the key in an owner-only file and configure the daemon:

```toml
[parcel]
enabled = true
account_email = "you@example.com"
schedule = "0 * * * *"
api_key_file = "parcel-key"
```

The key file path is relative to the configuration file. Instead of a key file, you can set `api_key_env` to the name of an environment variable, or set `MSGVAULT_PARCEL_API_KEY` in the daemon's environment. The CLI doesn't send its shell environment to the daemon. To sync right away, run `msgvault source parcel sync`.

Parcel limits reads to 20 per hour; choose a schedule well below that limit. Every sync examines every email returned by full-text search for each tracking number, and a number that prefixes many other numbers can slow the sync down. If a scheduled tick arrives during a sync, one follow-up sync runs immediately afterward and makes another Parcel read.

When a Parcel scan time includes no time zone, msgvault uses the daemon machine's local time zone; a container typically uses UTC unless `TZ` is set. The original scan date stays in the message. If a scan's time isn't recognized, msgvault archives the scan without a time and leaves it out of analytics views. Scans that Parcel no longer returns keep their archived times.

Links require full-text search and an email with a Message-ID. PostgreSQL indexes at most the first 600,000 characters or 700,000 bytes of each text field; a tracking number beyond that limit won't be found in the body. Emails too large for PostgreSQL's text index may also be unsearchable. A number in the subject can still match when the body is truncated.
