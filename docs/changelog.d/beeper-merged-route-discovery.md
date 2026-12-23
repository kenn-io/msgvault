### Bug fixes

- Person messaging routes can now find a merged Beeper chat from incoming messages when the roster omits the sender. Unverified member chats on the same source are omitted, while verified direct endpoints remain listed. Chats confirmed missing show `chat_gone` and sort after current chats by conversation ID until Beeper lists them again.
