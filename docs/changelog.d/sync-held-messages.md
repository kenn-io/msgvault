### Bug fixes

- Gmail and IMAP syncs store messages after every 25 downloads. Before, they kept up to 500 complete messages in memory first, so a page of large mails could end the daemon, and the next sync started with the same page.
