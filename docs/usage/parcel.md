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

The key file path is relative to the configuration file. Alternatively, set `api_key_env` to the name of an environment variable, or use `MSGVAULT_PARCEL_API_KEY` in the daemon's environment. The CLI doesn't send its shell environment to the daemon. Run `msgvault source parcel sync` to sync now.

Parcel limits reads to 20 per hour. Choose a schedule well below that limit. Every sync examines every email returned by full-text search for each tracking number. A number that prefixes many other numbers can make a sync slow. If a scheduled tick arrives during a sync, one follow-up sync runs immediately afterward and makes another Parcel read.

Parcel scan times without a time zone use the daemon machine's local time zone. A container typically uses UTC unless `TZ` is set. The original scan date remains in the message. A scan whose time isn't recognized is archived without a time and left out of analytics views. Scans Parcel no longer returns keep their archived times. Date-only delivery estimates stay calendar dates.

Links require full-text search and an email with a Message-ID. PostgreSQL indexes at most the first 600,000 characters or 700,000 bytes of each text field; a tracking number beyond that limit won't be found in the body. Emails too large for PostgreSQL's text index may also be unsearchable. A number in the subject can still match when the body is truncated.
