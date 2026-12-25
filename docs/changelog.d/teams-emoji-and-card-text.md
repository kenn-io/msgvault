### Bug fixes

- **Keep emoji and card text in Teams messages.** Emoji now stay in the message, so a reply of just 👍 is no longer blank. Cards posted by apps keep their facts (such as Status and Assignee), formatted text, and tables, and hero, thumbnail, and Microsoft 365 connector cards are no longer blank. Search finds the card text, but full-text search doesn't match emoji. To fix messages you already archived, run `msgvault source teams sync <email> --full`.
