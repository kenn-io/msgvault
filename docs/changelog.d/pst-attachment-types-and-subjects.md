### Bug fixes

- PST import now keeps attachments whose saved file type includes extra details, such as `text/calendar; method=REQUEST`. These attachments used to be missing from the message, and invitations among them never reached your calendar.
- PST import now uses the subject Outlook stored when a message's saved internet headers have no `Subject` line. These messages used to be archived with a blank subject.
