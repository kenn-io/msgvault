### Bug fixes

- Granola sync now keeps archived transcripts when Granola stops returning them, pages large transcripts via `/v1/notes/{id}/transcript` on `TRANSCRIPT_TOO_LARGE` / HTTP 413, reads `speaker.attribution` for phone and watch recordings without mislabeling unknown speakers as "Me", omits `[00:00]` timestamps on untimed transcript lines, and keeps incremental sync checkpoints within the listed timestamps so concurrent edits and new notes are not skipped.
