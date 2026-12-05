### New features

- Track deletions in scanned IMAP folders when `sync.imap_skip_folders` excludes
  only Trash or Junk mailboxes. Messages deleted from scanned folders or moved
  into a skipped Trash or Junk folder now receive deletion marks and become
  eligible for `gc`, while memberships and labels from skipped folders remain
  untouched. On servers that advertise no `\Trash` role, every supported common
  Trash folder name retains deletion marks during sync, and fallback Trash or
  Junk names carrying `\All`, `\Archive`, `\Sent`, or `\Drafts` roles are not
  treated as discard folders.
