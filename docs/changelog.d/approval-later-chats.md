### Bug fixes

- A person-wide send approval no longer covers chats that are archived after it. `message send` refuses such a chat with reason `approval_predates_chat` until you approve the person again, as it already does for email addresses that were added later.
