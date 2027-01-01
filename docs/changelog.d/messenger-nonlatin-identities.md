### Bug fixes

- Facebook Messenger imports now keep participants whose names differ only in non-Latin characters separate and recognize owners whose names have no ASCII slug as outgoing (`is_from_me`), atomically migrating an unambiguous pre-hash mixed-script owner source in place.
