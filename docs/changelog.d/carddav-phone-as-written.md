### Bug fixes

- Publishing a person to CardDAV now keeps phone numbers as they were saved. Previously `020 7946 0018` became `+02079460018` on the server, which can't be dialed. Reformatting an inferred phone number on a published card now requires approval before the card is published again.
