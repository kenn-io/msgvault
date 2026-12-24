### Bug fixes

- Beeper sync now distinguishes a closed desktop app, a disconnected account, and a reinstall. Scheduled sync resumes when saved messages match again.
- Search Beeper messages by link preview text and updated contact names. Failed replies no longer close open questions.
- Merged Beeper chats stay together. Run `msgvault source beeper sync --full` once to regroup messages that moved back to the original chats.
