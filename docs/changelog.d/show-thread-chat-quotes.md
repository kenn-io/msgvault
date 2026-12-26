### Bug fixes

- **Chat text that starts with `>`.** `msgvault show-thread` and `msgvault show-message --strip-quoted` now remove quoted lines and signatures only from email. A chat message such as `> 50 guests means we need the big hall` no longer prints as an empty message. See [show-thread](cli-reference.md#show-thread).
