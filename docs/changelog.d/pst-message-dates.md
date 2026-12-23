### Bug fixes

- Importing an Outlook PST file now stores the correct message dates. Dates used to land thousands of years in the future, and messages without internet headers were left without a sent date. To fix messages you already imported, run `msgvault repair-dates --apply`; importing the PST file again does not change them.
