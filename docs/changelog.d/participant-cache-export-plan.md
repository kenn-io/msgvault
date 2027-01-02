### Bug fixes

- Analytics cache rebuilds on SQLite archives with large WhatsApp, SMS, or iMessage histories no longer scan an entire source's messages for each participant identifier. The participant and participant-identifier exports now look up native message history by participant index and compute chat provenance once per export.
