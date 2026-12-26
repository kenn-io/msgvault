### Bug fixes

- Searches by To, Cc, or Bcc address now find Outlook mail imported from PST files when the message has no internet headers but the PST lists recipient addresses. To repair earlier imports, first gather every PST file for the account. Running `msgvault remove-account you@work.com --type pst` permanently deletes all mail imported from PST files under that address. Then import each file again with `msgvault import-pst you@work.com archive.pst`.
