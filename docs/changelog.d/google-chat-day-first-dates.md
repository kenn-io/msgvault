### Bug fixes

- Google Chat Takeout imports now read English dates that put the day first and use 24-hour time, such as `Tuesday, 4 March 2025 at 15:01:45 UTC`, so those messages appear in date lists, the timeline, and analytics. Messages already imported without a date stay undated when you import the Takeout again. To date the ones in this form, run `msgvault remove-account you@example.com --type google_chat`, then import again. Removal is permanent, so do this only if you still have every Takeout part you imported.
