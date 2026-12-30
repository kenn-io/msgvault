### Bug fixes

- Circleback sync archives the other meetings when one meeting or transcript
  cannot be read, and still reports the unreadable one. A meeting that was
  deleted in Circleback before its transcript arrived no longer fails every sync.
- Notion sync continues with visible meetings when an earlier meeting that still
  waits for its transcript cannot be loaded.
- GitHub sync archives your other discussions when an organization refuses access
  to one of them.
