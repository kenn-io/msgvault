### Bug fixes

- Stop a Beeper sync with an error when one reply is larger than 64 MiB, instead of reading it into memory without a limit.
- Stop a Twenty sync with an error when the server repeats a page, sends more than 100,000 pages, or returns more than 64 MiB of participants for one page of recordings. Before, the sync could run forever and block other syncs.
