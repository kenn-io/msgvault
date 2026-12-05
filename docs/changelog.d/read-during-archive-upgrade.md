### Improvements

- Start the daemon HTTP server and answer health and saved-message requests while archive upgrades finish in the background. CardDAV sync and publishing pause until the upgrade finishes, and the web app warns when saved results may be out of date.
