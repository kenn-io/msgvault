### Bug fixes

- Importing an Outlook `.pst` file now preserves HTML message bodies stored as binary (`PidTagHtml`), and reports unreadable or oversized HTML bodies as import omissions rather than silently importing empty messages.
