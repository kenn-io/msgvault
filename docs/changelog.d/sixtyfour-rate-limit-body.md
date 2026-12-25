### Bug fixes

- A Sixtyfour lookup that hits the rate limit is now treated as rate limited even when the error reply is too large or cut off. If the lookup has retries left, msgvault bases the delay before the next one on the wait Sixtyfour requests, when that request is valid.
