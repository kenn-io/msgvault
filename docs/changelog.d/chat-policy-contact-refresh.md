### Bug fixes

- Changing which chats are included during [Beeper sync](usage/beeper.md) no longer refreshes unrelated contacts while holding the database write lock. Scheduled activity updates save progress after each contact so they can resume after an interruption.
