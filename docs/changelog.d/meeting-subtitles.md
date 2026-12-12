### New features

- `msgvault meetings context --format srt|vtt`, `POST /api/v1/meetings/context`, and the `get_meeting_context` MCP tool export one archived meeting's transcript as SRT or WebVTT subtitles, with cue times measured from the recording start and speaker labels on each cue. Export needs a known recording start and complete transcript timing, and daemon API schema 5.66.0 or newer.
