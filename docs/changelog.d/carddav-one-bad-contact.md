### Bug fixes

- One contact that msgvault cannot read no longer stops its whole CardDAV address
  book from syncing. The contact keeps what was saved before, and the daemon log
  names it. A full sync does not treat it as deleted.
- Contacts and calendar events with control characters now sync. The characters
  are replaced in the saved copy.
- Address books with large contact photos now sync in smaller requests instead of
  failing.
