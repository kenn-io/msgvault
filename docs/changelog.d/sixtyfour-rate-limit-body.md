### Bug fixes

- A Sixtyfour lookup that hits the rate limit is now treated as rate limited and keeps the requested wait, even when the error reply is too large or cut off.
