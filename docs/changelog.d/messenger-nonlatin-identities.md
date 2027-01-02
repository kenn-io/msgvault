### Bug fixes

- Facebook Messenger imports now keep participants whose names differ only in non-Latin characters separate, recognize owners whose names have no ASCII slug as outgoing (`is_from_me`), and match re-imported messages by sender, timestamp, and text without rewriting archived rows.
