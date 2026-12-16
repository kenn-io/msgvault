### Bug fixes

- Person messaging routes can now find a new merged Beeper chat from incoming
  messages when the roster omits the sender. Chats that Beeper confirms are
  gone appear last with the reason `chat_gone` until Beeper lists them again.
