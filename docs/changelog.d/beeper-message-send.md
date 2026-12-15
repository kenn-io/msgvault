### New features

- Add `msgvault message send` to send text, one file, or both to an archived Beeper chat. Sending is owner only and requires the source's `[[beeper.drafts]]` grant, draft lint without errors, and a contact delivery policy that admits the chat: it must be an archive-verified direct route to one person whose person-wide policy is `send_allowed`. Every other chat is refused with `draft_required` before Beeper is contacted. Sends are posted once and never retried.
