### Bug fixes

- Publishing a reviewed contact again checks that the contact is still the one
  you reviewed when the CardDAV server sends an ETag that is not valid UTF-8.
  Before, an older approval was accepted after the contact had changed.
