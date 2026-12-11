### New features

- `msgvault timeline`, `GET /api/v1/timeline` (API schema `5.89.0`), and the MCP `timeline` tool return a bounded day, relationship (`--with`), or anchor (`--around`) view over archived messages, meetings, linked transcripts, open loops, briefs, and daily notes. Delegated tokens require `message.read` and also require `calendar.event.read` to include meetings, upcoming events, `evt:` anchors, or `get_meeting_record` open targets.
