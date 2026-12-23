### Upgrade notes

- **The archive upgrades on first start.** Upgrading adds an index for scoped archive statistics. Older msgvault binaries refuse upgraded SQLite archives; upgrade the daemon and any embedded `pkg/archive` readers together.
