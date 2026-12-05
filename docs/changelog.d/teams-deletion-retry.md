### Bug fixes

- If msgvault can't save a Teams deletion, the next sync tries again. Sources
  shows which post failed and why. After an interrupted full sync, the next
  sync rereads unfinished chats and channels from the start, which can take
  longer on a large archive. Once this release updates an archive, older
  msgvault versions can't open it.
