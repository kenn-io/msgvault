### Upgrade notes

- **Hex sync follows Hex's Keep audio setting by default.** When `recordings` is unset in `[[hex]]`, `sync-hex` now archives WAV tracks from Hex's default store (and its aliases) whenever Hex's **Keep audio** is set to an explicit period (`day`, `week`, `month`, or `forever`). Set `recordings = false` to skip audio; explicit `true` or `false` still wins.
