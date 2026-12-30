### Improvements

- After an upgrade changes how msgvault reads email, sync fetches new mail without waiting for the daemon to rebuild saved email text. Until each message is updated, reading and search use its previous text.
