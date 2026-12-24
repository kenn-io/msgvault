### New features

- Your phone's contacts can now follow msgvault without publishing people one at a time. Run `msgvault carddav books set-role` with `--publish-policy all`, or turn on **Publish everyone on sync** in the Web UI, and each CardDAV sync publishes every eligible saved person, including their Private Notes. People waiting for review or with a conflict are held back, and people you unpublish or delete on your phone stay off that book until you publish them again. Manual publishing remains the default.
