### Bug fixes

- A Teams attachment whose link is not a web address is no longer stored as an
  attachment. Its sender could make it point at a file in the archive. Run
  `msgvault source teams sync <email> --full` once to remove existing ones.
