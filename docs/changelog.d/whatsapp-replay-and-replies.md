### Bug fixes

- WhatsApp Android re-imports now merge each text field (caption, footer, address, transcript, vCard, UI text, and message text) individually so incomplete databases keep archived values, non-empty updates apply even when shorter, alias copies only fill missing fields without replacing or clearing saved text, and failed alias file copies retry cleanly; Android replies also resolve strictly within their conversation and repair provably wrong cross-chat links. Captions removed in WhatsApp remain in the archive.
