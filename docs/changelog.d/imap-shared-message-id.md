### Bug fixes

- IMAP syncs now archive an email whose Message-ID belongs to a different archived email, such as the next scan from a device that uses one ID for every mail. Before, it was skipped if the other email was in another folder or no longer on the server. Emails that were already skipped are not fetched again.
