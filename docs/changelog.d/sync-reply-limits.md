### Bug fixes

- Stop a Beeper sync with an error when one reply is larger than 64 MiB, instead of reading it into memory without a limit.
- Stop a Twenty sync with an error when the server repeats a page or returns more than 50,000 participants for one page of recordings. Before, the sync could run forever and block other syncs.
