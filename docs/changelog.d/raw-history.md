### New features

- When a sync or import changes a message's raw bytes, msgvault keeps the previous payload. `show-message` and the message API list each replacement time and format. The saved bytes cannot be viewed yet. Discord attachment links that only get a new signature add no history. History has no retention cap, so a bulk format conversion that changes decoded bytes keeps one copy per converted message.
