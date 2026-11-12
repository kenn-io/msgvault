### New features

- Call imports require `record_id` to equal `native_call_id` when supplied,
  so reimporting the same call replaces its evidence and counts it once.
- [Call history](usage/call-history.md) shows how often you call each person. Use `msgvault calls import`, `msgvault calls list`, and `msgvault calls summary` to import, browse, and count calls. Summaries count only calls where you and that person attended; invitations never count as calls. These commands require HTTP API schema 5.47.0.
