### Bug fixes

- An agent without `verification.read` finds new messages by their words soon after
  they arrive, also while msgvault is busy with syncs or indexing. Before, the
  check for sign-in codes could fall more than a day behind, and searches left
  those messages out.
