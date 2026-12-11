### Improvements

- In the terminal app, press `r` to retry a failed list or message load, attachment action, message save, deletion staging, or brief command. Retrying a brief rejection never rejects a newer brief than the one on screen. After a failed brief generation, the overview reloads any brief the daemon saved, and `r` warns that generating again may charge twice.
- `POST /api/v1/people/{id}/brief/reject` accepts an optional `version`, so a client rejects only the brief it showed and gets `409 person_brief_version_changed` when a newer one replaced it.
