### Bug fixes

- The macOS and Linux installer now stops, and keeps the msgvault you had, when it can't check a download against the release's checksum. It used to warn and install anyway. Set `MSGVAULT_SKIP_CHECKSUM=1` to install without the check.
