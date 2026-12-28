### Bug fixes

- Editing an email draft with `draft-edit` now keeps its Sender header, and editing a forwarded draft also keeps Reply-To, so replies still go to the address you chose. If either header is invalid or repeated, the edit is refused and the draft stays unchanged.
