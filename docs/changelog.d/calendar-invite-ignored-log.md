### Bug fixes

- msgvault now logs a warning when it leaves an emailed invitation out of the calendar because the sender isn't the organizer, the invitation names no organizer, or the email failed the sender check (DMARC). See [Invitations in email](cli-reference.md#invitations-in-email) for the rules and how to add such an event yourself.
