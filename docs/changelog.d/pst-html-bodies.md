### Bug fixes

- Importing an Outlook `.pst` file now preserves HTML message bodies stored as binary (`PidTagHtml`) or ANSI (`PidTagBodyHtml`) properties, and reports unreadable or oversized body properties as import omissions rather than silently importing empty messages.
