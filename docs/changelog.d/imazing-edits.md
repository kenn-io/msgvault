### Bug fixes

- Re-importing an iMazing CSV with blank text now keeps the archived text.
  A valid `Edited Date` or a change to existing nonblank text marks a message
  as edited. msgvault does not treat `Deleted Date` as evidence of deletion
  or unsending.
