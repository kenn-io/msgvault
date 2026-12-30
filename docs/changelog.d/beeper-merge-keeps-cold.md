### Bug fixes

- Keep a chat set to `cold`, `stub`, or `skip` that way when you merge it with
  another chat in Beeper, or split a merged chat. Before, its messages came back
  into the default search and could go to your embedding and AI providers. The
  daily full check also corrects chats that you merged before. Text that was sent
  already cannot be called back.
