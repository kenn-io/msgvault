### Bug fixes

- A Sixtyfour lookup that hits the rate limit is now treated as rate limited and waits as long as Sixtyfour asks, up to 15 minutes, even when the error reply is too large or cut off.
