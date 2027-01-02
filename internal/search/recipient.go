package search

import (
	"fmt"
	"strings"
)

// RecipientLookup returns the message condition and an optional SQLite lookup
// for a trusted to, cc, or bcc role. Both use the same arguments.
func RecipientLookup(role, addr, eligible string, owners func() string, lower func(string) string, postgres bool) (condition, matching string, args []any) {
	if strings.ToLower(addr) == Me {
		if postgres {
			return "m.id = ANY(ARRAY(" + ownerRecipientRows(role, "", owners) + "))", "", nil
		}
		return ownerRecipientCondition(role, owners), ownerRecipientRows(role, " INDEXED BY idx_message_recipients_participant", owners), nil
	}
	match, storedMatch, exact, arg := recipientAddressMatch(role, addr, lower)
	args = []any{arg, arg}
	matching = recipientLookup(role, match, eligible, storedMatch, exact, postgres)
	if postgres {
		// Compute recipient IDs once. Without statistics, IN can
		// choose a nested loop that rescans them for each message.
		return "m.id = ANY(ARRAY(" + matching + "))", "", args
	}
	return fmt.Sprintf(`(EXISTS (
				SELECT 1 FROM message_recipients mr2 JOIN participants p2 ON p2.id = mr2.participant_id
				WHERE mr2.message_id = m.id AND mr2.recipient_type = '%s' AND %s AND %s
			) OR m.id IN (SELECT mr2.message_id FROM message_recipients mr2 WHERE %s))`, role, match, eligible, storedMatch), matching, args
}

// RecipientExclusion excludes matches from either recipient address source.
func RecipientExclusion(role, addr, eligible string, owners func() string, lower func(string) string) (string, []any) {
	if strings.ToLower(addr) == Me {
		return "NOT " + ownerRecipientCondition(role, owners), nil
	}
	match, storedMatch, _, arg := recipientAddressMatch(role, addr, lower)
	storedRows := "SELECT mr2.message_id FROM message_recipients mr2 WHERE " + storedMatch
	return "(" + fmt.Sprintf(`NOT EXISTS (
			SELECT 1 FROM message_recipients mr2
			JOIN participants p2 ON p2.id = mr2.participant_id
			WHERE mr2.message_id = m.id
			AND mr2.recipient_type = '%s'
			AND %s
			AND %s
		)`, role, match, eligible) + " AND m.id NOT IN (" + storedRows + "))", []any{arg, arg}
}

// ownerRecipientRows selects the messages addressed to the archive owner in one role.
func ownerRecipientRows(role, index string, owners func() string) string {
	return "SELECT mr2.message_id FROM message_recipients mr2" + index + " WHERE mr2.recipient_type = '" + role + "' AND mr2.participant_id IN (" + owners() + ")"
}

// ownerRecipientCondition tests whether message m is addressed to the archive owner.
func ownerRecipientCondition(role string, owners func() string) string {
	return "EXISTS (" + ownerRecipientRows(role, "", owners) + " AND mr2.message_id = m.id)"
}

// recipientLookup combines message IDs from both address sources.
// PostgreSQL collects them in an array. SQLite probes for selectivity.
func recipientLookup(role, match, eligible, storedMatch string, exact, postgres bool) string {
	const rows = "SELECT mr2.message_id FROM message_recipients mr2"
	main, stored := rows, rows
	if !postgres {
		main += " INDEXED BY idx_message_recipients_participant"
		if !exact {
			// SQLite otherwise scans all recipients for a fragment.
			stored = main
		}
	}
	return fmt.Sprintf(`%s WHERE mr2.recipient_type = '%s' AND mr2.participant_id IN
		(SELECT p2.id FROM participants p2 WHERE %s AND %s)
		UNION ALL %s WHERE %s`, main, role, match, eligible, stored, storedMatch)
}

// recipientAddressMatch returns participant and stored-address predicates,
// whether the lookup is exact, and the argument shared by both predicates.
func recipientAddressMatch(role, addr string, lower func(string) string) (string, string, bool, any) {
	rows := `mr2.recipient_type = '` + role + `' AND `
	addr = strings.ToLower(addr)

	if condition, pattern, ok := DottedAddressMatch("p2.email_address", addr, lower); ok {
		stored, _, _ := DottedAddressMatch("TRIM(mr2.email_address)", addr, lower)
		return condition, rows + stored + " AND " + MissingEmailSet("participants", "mr2.participant_id"), false, pattern
	}
	if address, err := ParseAccountAddress(addr); err == nil {
		return "LOWER(p2.email_address) = ?", rows + `mr2.email_address IS NOT NULL AND TRIM(mr2.email_address) <> ''
 AND LOWER(TRIM(mr2.email_address)) = ? AND ` + MissingEmail("participants", "mr2.participant_id"), true, address
	}
	return `LOWER(p2.email_address) LIKE ? ESCAPE '\'`, rows + `LOWER(TRIM(mr2.email_address)) LIKE ? ESCAPE '\' AND ` + MissingEmailSet("participants", "mr2.participant_id"), false, "%" + escapeLike(addr) + "%"
}
