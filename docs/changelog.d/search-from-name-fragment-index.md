### Improvements

- On SQLite archives, `msgvault search 'from:<name>'` with part of a sender's
  name, address, or phone number now looks the text up in the archive's
  metadata search indexes instead of reading every sender row. Searches for
  an uncommon name no longer slow down as the archive grows. Fragments shorter
  than three characters still read every sender row.
