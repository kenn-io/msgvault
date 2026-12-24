### Bug fixes

- Imports of Apple Mail, WhatsApp backups, and Telegram exports no longer follow
  a symbolic link that leads out of the imported folder. An export from somebody
  else could use one to put your private files into the archive.
- The Apple Mail import no longer hangs on a named pipe in a mailbox folder.
