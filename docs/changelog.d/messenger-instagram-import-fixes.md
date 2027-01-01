### Bug fixes

- Facebook Messenger HTML imports now split participant lists joined with `and`, warn when messages have no recognized sender, preserve message boundaries when a body line matches a participant name, parse current Meta HTML date layouts (`Jun 10, 2025 10:15:03 pm`, `Jul 12, 2024 4:55:32pm`), and extract `ul._a6-q` reactions into reaction records instead of body text while updating previously imported messages in place.
- Facebook Messenger imports now keep participants whose names differ only in non-Latin characters separate and recognize owners whose names have no ASCII slug as outgoing (`is_from_me`).
- Instagram imports now isolate unaccepted `message_requests` senders per thread so strangers sharing a friend's display name stay separate (while keeping accepted requests in one contact) and save the account owner's default identity so received messages count as contact.
