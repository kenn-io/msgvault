### Bug fixes

- Google Voice imports now read truncated and duplicate-numbered Takeout HTML files from content and report any skipped files in the summary.
- Google Voice imports now archive local MMS photos, videos, and vCard contact cards as attachments (recording explicit unavailable records when local files are missing), and archive recorded call audio like voicemails.
- Google Voice imports now identify outgoing texts by the owner's phone number regardless of localized self labels, resolve outgoing-only chat recipients from filenames or unique export contacts, keep unresolved outgoing-only chats in separate conversations while reporting messages without recipients, and classify calls from explicit filenames and title prefixes rather than substring matches.
