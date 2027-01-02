### Upgrade notes

- **Person-wide send approvals require re-approval for direct chats after updating.** Existing person-wide `send_allowed` rules no longer cover direct chats after the update, and `msgvault message send` blocks them with `approval_predates_chat` until you approve the person again. Read the current revision with `msgvault person read-delivery-policy <person-uid>`, then re-approve with `msgvault person set-delivery-policy <person-uid> send_allowed --person-all-routes --expected-revision <revision> --reason '<reason>'`. Account-wide `send_allowed` rules do not need re-approval.
