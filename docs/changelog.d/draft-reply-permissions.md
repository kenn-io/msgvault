### Bug fixes

- An agent now needs `message.read` in addition to `draft.create` to create a
  reply draft, because the reply shows it the recipients and subject of the
  message. Without `verification.read`, an agent can no longer reply to a message
  that contains a sign-in code, or read
  or edit a draft that contains one.
