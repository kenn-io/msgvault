---
last_edited: "2026-11-30"
title: Standing Instructions
description: Keep a person's stated communication preferences with their profile and review changes as the owner.
---

Keep a person's stated communication preferences with their profile. For example,
record “call me Vee” or “no calls before 9am.” An instruction describes what the
person asked for. An owner's rule about managing their own work belongs elsewhere.

Instructions narrow how you communicate. They never authorize sending, adding
recipients, forwarding, or using another address. A delivery policy must authorize
any send separately. Saving text does not grant permission to act on it; the ledger
does not classify natural language as delivery authorization. Contact scope must
still refer to a current contact point belonging to the person.

## Record an instruction

```bash
msgvault person instructions add 42 --kind address_as --text 'Call me Vee' --value Vee
msgvault person instructions add 42 --kind timing --text 'No calls before 9am'
msgvault person instructions add 42 --kind avoid_address --text 'Do not use this address' --contact-point 17
msgvault person instructions list 42
```

The person and contact point must already exist. A scoped contact point must be
current and belong to that person. Instructions also work for people with no
linked archive participants.

Choose one of `address_as`, `prefer_channel`, `avoid_channel`, `avoid_address`,
`timing`, `format`, `topic`, or `other`. `address_as` requires a value. Channel
instructions require `email`, `phone`, `sms`, `chat`, or `in_person` as their
value. `avoid_address` requires `--contact-point`.

Keep text to one statement of at most 280 characters. Values may contain up to
64 characters. Semicolons, line breaks, and NUL characters are not accepted.
The ledger normalizes text for identity: capitalization,
compatibility characters, extra whitespace, and trailing punctuation do not
create a distinct instruction.

Adding an `address_as` or `prefer_channel` instruction supersedes the previous
active instruction of that kind within the same contact scope. Adding the same
live instruction twice returns a conflict. After revocation or rejection, the
same text may be added as a new instruction with its own history.

## Review or change an instruction

```bash
msgvault person instructions review --limit 50
msgvault person instructions get 123
msgvault person instructions confirm 123 --revision 2 --text 'Call me Vale' --value Vale
msgvault person instructions reject 123 --revision 3 --reason 'Incorrect statement'
msgvault person instructions unsure 123 --revision 2 --reason 'Needs checking'
msgvault person instructions revoke 124 --revision 1 --reason 'No longer applies'
```

Only the owner can use these commands or their HTTP endpoints. Delegated tokens
receive `401 unauthorized` for all instruction operations, including reads.
The review table shows the person ID and scope: `person` means the whole person;
a contact scope shows its address kind and address.
The list, review, and get output shows each instruction's revision. Pass that
revision with `--revision` when deciding. A change since that read returns
`409 instruction_conflict`; inspect the instruction again before retrying.

Owner-entered instructions become active immediately. Confirmation can edit
kind, text, and value and clears the review marker. Marking an instruction
unsure keeps it active and puts it in the review queue. Reject and revoke end
an active instruction. Ending a replacement does not reinstate the instruction it
superseded. Terminal history cannot be confirmed back into use.
Confirmation can suggest saving a nickname or selecting a primary channel;
those suggestions are advisory and the CLI never applies them.

Instructions whose contact scope is missing or retired also appear in review,
even after confirmation. CLI output marks their scope as `(missing)`.
The review queue returns the oldest updated instructions first, in batches of
50 by default (1–200 with `--limit`). Run it again after recording decisions;
unsure and missing-scope instructions can remain in the queue.

Extraction proposals and evidence healing are outside this owner-only phase.

## Expiry and history

Use `--until YYYY-MM-DD` for a temporary instruction. The date is interpreted at
midnight UTC, must be in the future, and may be no more than 183 days away.
Expired instructions disappear from the default list and review queue when read, even without a
background worker. The stored lifecycle status can still be `active`. Adding the
same instruction again, or confirming an edited instruction into its key, records an expiry event
for the ended active row before using that key. The old row remains in history.

The table shows each instruction’s revision and validity deadline.
Use `list 42 --all` to include every lifecycle status and expired rows. Add
`--json` to any instruction command for structured output. Owner decisions and
merge or split changes leave events in the ledger. Event history is retained for
recovery and audit; a separate event-history reader is outside this owner phase.

## Merges and splits

A merge carries owner instructions and rejection history to the surviving
person. Matching active instructions combine under one identity, retaining the
latest owner decision's wording and validity. Their events remain linked.
Conflicting active single-valued instructions enter the review queue. Rejecting
or revoking the only alternative, or editing it to another kind, clears the
remaining conflict marker. Reads also stop showing a conflict when its alternative
expires; the next owner write reconciles the stored marker. An owner unsure
marker stays until the owner decides on that instruction.
Contact scopes follow an exact matching surviving contact point; a missing
scope is reported for review.

An exact split restores the pre-merge rows and their event links while preserving
later owner decisions. Instructions on the recreated person enter the review
queue with `split`. A partial split leaves instructions on the source person
and reports absorbed-origin rows as ambiguous.

## HTTP API

| Operation | Endpoint |
|---|---|
| List a person's instructions | `GET /api/v1/people/{id}/instructions?status=&include_expired=` |
| Add an owner instruction | `POST /api/v1/people/{id}/instructions` |
| Read an instruction | `GET /api/v1/person-instructions/{id}` |
| Review queue | `GET /api/v1/person-instructions/review?limit=50` |
| Record an owner decision | `POST /api/v1/person-instructions/{id}/decisions` |

An explicit `status=expired` filter includes stored expired rows. Other rows
past their deadline remain hidden unless you pass `include_expired=true`,
including when filtering for `status=active`. For elapsed rejection history, use
`status=rejected&include_expired=true`.

An add request accepts `kind`, `text`, `value`, `contact_point_id`, and
`valid_until` (an RFC 3339 timestamp). A decision accepts `action`,
`expected_revision`, `reason`, and an optional `edit` containing `kind`, `text`,
and `value`. Decisions return `instruction` and `follow_ons`.

Invalid instruction content returns `400 instruction_invalid`. Missing people
or instructions return 404. Duplicate live keys, stale revisions, and invalid
lifecycle transitions return `409 instruction_conflict`. An unavailable ledger
returns 503. Responses use `Cache-Control: no-store`.

Subset exports remap current contact scopes and instruction identities. Historical
event keys and payloads remain unchanged audit identities from the source archive.
They are not lookup keys for the destination archive.
