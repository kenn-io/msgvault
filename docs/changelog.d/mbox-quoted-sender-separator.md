### Bug fixes

- MBOX import now splits messages at separator lines whose sender has a quoted
  name with a space, such as `"rail desk"@example.org`, instead of folding that
  message into the previous one.
