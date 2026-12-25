### Bug fixes

- `msgvault search` and the terminal UI's message lists, chat lists, and message view now show mail and chat dates in your time zone. Before, they used UTC, so evening mail in New York showed the next day's date. Dates follow `[activity] timezone` if you set it, otherwise the computer's time zone. Calendar events keep their dates.
