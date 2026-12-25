### Bug fixes

- `draft reply` to a message you sent now goes to the people you sent it to, instead of to you.
- `draft reply --all` now works when the original email's To or Cc line has semicolons between addresses. If msgvault can't read every recipient, it refuses the draft instead of leaving someone out.
- Replies to emails with an older character encoding in the subject no longer start with "Re: Re:".
- New email drafts now show your name on the From line when msgvault can find it, not only your address. Gmail drafts use your send-as name; IMAP drafts use the name most often on mail you sent from that address. To choose another, pass `--from 'Ann Lee <ann@example.com>'`.
- `draft get` now shows an email draft's sender, recipients, subject, and attachment names.
- `draft edit` can now change words in formatted drafts that contain bold text or lists, and delete whole paragraphs or list items. It still refuses some edits, such as adding a list item; see [draft editing](cli-reference.md#draft-get-draft-edit-draft-delete-and-draft-recover).
- `draft edit` can now add words right before or after a bold word with no other formatting, and edit drafts whose list items start with typed numbers, such as "1. Plan".
- Creating or editing a large Gmail draft now has five minutes to upload instead of 30 seconds.
