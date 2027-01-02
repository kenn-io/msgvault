### Bug fixes

- An empty or unreadable mbox or PST file no longer blocks the next file you import for the same address. If an old checkpoint from one of these failures still blocks your import, rerun it once with `--no-resume`.
