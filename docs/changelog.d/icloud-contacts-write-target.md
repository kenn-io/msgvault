### Bug fixes

- iCloud Contacts can now be a CardDAV write target even when iCloud omits
  delete permission from its discovery response. For an existing account,
  rerun `add-carddav --icloud` with the same connection name and settings to
  refresh permissions, then check your book roles with `carddav books`.
