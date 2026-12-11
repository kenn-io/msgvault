### Improvements

- In the terminal app, press `r` to retry a failed list or message load, attachment action, message save, deletion staging, or brief command. Retrying a brief rejection never rejects a newer brief than the one on screen, and retrying a brief generation whose answer was lost returns that generation's result instead of paying for another.
- `POST /api/v1/people/{id}/brief/reject` accepts an optional `version`, so a client rejects only the brief it showed and gets `409 person_brief_version_changed` when a newer one replaced it.
- `POST /api/v1/people/{id}/brief/generate` accepts an optional `run_id`. Repeating the request with the same ID returns that run's result, or `409 person_brief_run_running` while it runs, instead of generating again.
