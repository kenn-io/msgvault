### Bug fixes

- CardDAV sync now decodes contact names from older vCard 2.1 cards, so a name
  no longer appears as `=D0=90=D0=BD=D0=BD=D0=B0` instead of `Анна`. A contact
  that already synced keeps its encoded name until its card changes on the
  server.
