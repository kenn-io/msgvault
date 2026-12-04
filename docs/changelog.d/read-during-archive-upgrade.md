### Improvements

- Start the daemon HTTP server and answer health and saved-message requests while SQLite and PostgreSQL archive upgrades, initial conversation policy refreshes, and CardDAV schedule checks finish in the background. The web app warns when saved results may be out of date.
