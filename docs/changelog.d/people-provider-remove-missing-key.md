### Bug fixes

- `person provider remove` now works while the daemon is stopped even if the provider's stored key is already gone. Before, it refused, although the same removal worked while the daemon was running.
