### Bug fixes

- A sync alert command that runs past 30 seconds is now stopped together with the programs it started. Before, a stuck `curl` or other helper kept running.
