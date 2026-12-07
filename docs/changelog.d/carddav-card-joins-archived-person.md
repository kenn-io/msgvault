### Bug fixes

- A CardDAV card whose email or phone belongs to a person created from archived
  history is now attached to that person, instead of creating a second profile
  that has the name but no history. If the archived person has no name, they
  take the card's name and contact details. If the address belongs to several people,
  the card waits for [identity match review](usage/people.md#review-identity-matches).
  To find duplicates left by earlier syncs, run
  `msgvault carddav bind-participants --dry-run`, then merge them with
  `person merge`.
