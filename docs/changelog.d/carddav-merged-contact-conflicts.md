### Bug fixes

- After you merge or split people in msgvault, editing one of their imported contacts in your address book no longer causes a CardDAV conflict when nothing else changed in msgvault. Contacts you have published back to the address book can still conflict. Contacts merged before this fix still show one conflict per card, the next time that card changes. Find it with `msgvault carddav conflicts list` and resolve it once with `msgvault carddav conflicts resolve <conflict-id> keep_remote`; `keep_local` would copy the other card's details into this one.
