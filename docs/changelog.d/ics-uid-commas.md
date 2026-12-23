### Bug fixes

- Calendar events whose IDs differ after an unescaped comma now stay separate. Importing the same file again or rereading archived invitations adds the events under their full IDs and keeps the old entry. Later changes and cancellations from files or emailed invitations then apply only to the new entry, so the old one still shows its old time. A complete CalDAV sync marks the old entry as deleted from the server. If the old entry is a change to one date of a repeating event that still includes that date, the sync keeps it but hides it from the calendar instead.
