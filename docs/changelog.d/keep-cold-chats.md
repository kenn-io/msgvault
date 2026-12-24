### Bug fixes

- Merging two accounts keeps the setting of a chat that you made `cold`. Before,
  the merged chat could become `full` again, and its text was sent to the
  configured embedding and AI providers.
- Joining mail threads after an Outlook file import keeps a `cold` thread cold,
  including the messages it is joined with. Run `msgvault policy set` to change
  the result.
