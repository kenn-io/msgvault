### Improvements

- Newly archived HTML-only email, HTML chat messages, and feed items now turn into text the same way. Web and email links keep their addresses, as in `Shop (https://shop.example)`, and bold words no longer gain asterisks. In Beeper and Matrix, a mention keeps its link address after the person's name. Teams messages and Chatwoot HTML emails get the new text when a later sync fetches them again. To update older email and Beeper messages, run `msgvault repair-derived`.
