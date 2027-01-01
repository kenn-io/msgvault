### Bug fixes

- Facebook Messenger HTML imports now split participant lists joined with `and` using thread-wide sender evidence, warn when messages have no recognized sender, preserve message boundaries when a body line matches a participant name, parse current Meta HTML date layouts (`Jun 10, 2025 10:15:03 pm`, `Jul 12, 2024 4:55:32pm`), extract structured reaction lists into reaction records instead of body text, and fall back to flat line scanning whenever a page is not fully recognized as structured message blocks.
