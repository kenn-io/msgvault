package search

import (
	"strings"

	"go.kenn.io/msgvault/internal/identityindex"
)

// SenderDomainCondition matches the recorded domain on an explicit From row.
// A relayed author's envelope domain needs no participant eligibility.
func SenderDomainCondition(placeholder string, eligible SenderEligibility) string {
	support := ""
	if eligible != nil {
		support = ` AND ((mr.is_relayed AND COALESCE(mr.email_address, '') <> '') OR ` + eligible("p", "p.email_address", "email") + `)`
	}
	return `EXISTS (SELECT 1 FROM message_recipients mr JOIN participants p ON p.id = mr.participant_id WHERE mr.message_id = m.id AND mr.recipient_type = 'from' AND LOWER(` + identityindex.SenderDomainExpr("mr", "p") + `) = LOWER(` + placeholder + `)` + support + `)`
}

// escapeLike makes SQL LIKE wildcards literal with ESCAPE '\'.
func escapeLike(value string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(value)
}

// DottedAddressMatch matches a whole local part or domain, never a subdomain.
// Pass a trusted SQL column expression and a lowercase value.
func DottedAddressMatch(column, value string, lower func(string) string) (condition, pattern string, ok bool) {
	if strings.HasPrefix(value, "@") {
		return lower(column) + ` LIKE ? ESCAPE '\'`, "%" + escapeLike(value), true
	}
	if !isDottedAddress(value) {
		return "", "", false
	}
	return dottedAddressSQL(column, lower), dottedPattern(value), true
}

func dottedPattern(value string) string { return "%@" + escapeLike(value) + "@%" }

func isDottedAddress(value string) bool {
	return !strings.Contains(value, "@") && looksLikeDomain(value)
}

func dottedAddressSQL(column string, lower func(string) string) string {
	return `('@' || ` + lower("COALESCE("+column+", '')") + ` || '@') LIKE ? ESCAPE '\'`
}

// senderMatch classifies domains, complete addresses, and metadata fragments.
func senderMatch(value string) (operator, pattern string, metadata bool) {
	value = normalizeAddr(value)
	if isDottedAddress(value) {
		return "dotted", dottedPattern(value), false
	}
	if strings.HasPrefix(value, "@") {
		return "LIKE", "%" + escapeLike(value), false
	}
	if address, err := ParseAccountAddress(value); err == nil {
		return "=", address, false
	}
	return "LIKE", "%" + escapeLike(value) + "%", true
}

// SenderEligibility returns a predicate that permits matching one participant
// value. kind is "email", "phone" or "name". A nil function permits every
// value; callers reading a store that has already filtered values pass nil.
type SenderEligibility func(participant, value, kind string) string

// wrap requires eligibility of the sender participant p2's matched value.
func (eligible SenderEligibility) wrap(condition, value, kind string) string {
	if eligible == nil {
		return condition
	}
	return "(" + condition + " AND " + eligible("p2", value, kind) + ")"
}

func senderCondition(operator, pattern string, metadata bool, lower, fold func(string) string, eligible SenderEligibility) (string, []any) {
	if operator == "=" {
		// Match the existing case-insensitive email index for exact mailboxes.
		return "(" + eligible.wrap("LOWER(p2.email_address) = ?", "p2.email_address", "email") + ")", []any{pattern}
	}
	if operator == "dotted" {
		return eligible.wrap(dottedAddressSQL("p2.email_address", lower), "p2.email_address", "email"), []any{pattern}
	}
	columns := []struct{ column, kind string }{{"p2.email_address", "email"}}
	if metadata {
		columns = append(columns, struct{ column, kind string }{"p2.phone_number", "phone"},
			struct{ column, kind string }{"p2.display_name", "name"})
	}
	var parts []string
	var args []any
	for _, column := range columns {
		fn, arg := lower, "?"
		if column.kind == "name" {
			fn, arg = fold, fold("?")
		}
		condition := fn("COALESCE("+column.column+", '')") + ` LIKE ` + arg + ` ESCAPE '\'`
		parts = append(parts, eligible.wrap(condition, column.column, column.kind))
		args = append(args, pattern)
	}
	return "(" + strings.Join(parts, " OR ") + ")", args
}

// SenderIndex narrows a from: name fragment to the rows a substring index
// may match. Given the lowercased fragment, it returns subqueries yielding
// candidate message_recipients and participants ids, the one argument each
// subquery binds, and false when the index cannot serve the fragment.
type SenderIndex func(fragment string) (recipients, participants string, arg any, ok bool)

// SenderLookup matches one from: value through From rows and direct senders.
// Both forms bind identical arguments so adaptive search can switch between them.
// Callers supply trusted table references and the outer message alias.
//
// saved relates participant_id to a saved person's display_name, which a name
// fragment also matches for participants without an eligible name of their
// own. Pass "" when the participants relation already carries saved names.
func SenderLookup(value string, lower, fold func(string) string, messages, recipients, participants, alias, saved string, eligible SenderEligibility) (condition, matching string, args []any) {
	operator, pattern, metadata := senderMatch(value)
	participant, _ := senderCondition(operator, pattern, metadata, lower, fold, eligible)
	envelope := senderEnvelope(operator, lower)
	condition = `(EXISTS (SELECT 1 FROM ` + recipients + ` mr2 WHERE mr2.message_id = ` + alias + `.id AND mr2.recipient_type = 'from' AND mr2.is_relayed AND ` + envelope + `) OR EXISTS (SELECT 1 FROM ` + recipients + ` mr2 JOIN ` + participants + ` p2 ON p2.id = mr2.participant_id
  WHERE mr2.message_id = ` + alias + `.id AND mr2.recipient_type = 'from' AND ` + participant + ` AND NOT mr2.is_relayed)`
	if metadata {
		condition += ` OR EXISTS (SELECT 1 FROM ` + recipients + ` mr2 JOIN ` + participants + ` p2 ON p2.id = mr2.participant_id WHERE mr2.message_id = ` + alias + `.id AND mr2.recipient_type = 'from' AND ` + senderHeader(fold, eligible) + `)`
	}
	condition += ` OR EXISTS (SELECT 1 FROM ` + participants + ` p2 WHERE p2.id = ` + alias + `.sender_id AND ` + participant + `)` + ` AND ` + identityindex.RelayAbsentExpr(alias+".id", recipients)
	if savedName := senderSaved(metadata, saved, fold, eligible); savedName != "" {
		condition += ` OR EXISTS (SELECT 1 FROM ` + recipients + ` mr2 JOIN ` + participants + ` p2 ON p2.id = mr2.participant_id WHERE mr2.message_id = ` + alias + `.id AND mr2.recipient_type = 'from' AND ` + savedName + `)` +
			` OR EXISTS (SELECT 1 FROM ` + participants + ` p2 WHERE p2.id = ` + alias + `.sender_id AND ` + savedName + `) AND ` + identityindex.RelayAbsentExpr(alias+".id", recipients)
	}
	condition += `)`
	matching, args = SenderMatching(value, lower, fold, messages, recipients, participants, nil, saved, eligible)
	return condition, matching, args
}

// SenderMatching returns the message ids one from: value matches, as a union
// for "m.id IN (...)". With a nil index it binds SenderLookup's arguments.
// A name fragment otherwise compares every From row's envelope address and
// header name and every participant; an index that serves the fragment
// restricts those comparisons to its candidates.
func SenderMatching(value string, lower, fold func(string) string, messages, recipients, participants string, index SenderIndex, saved string, eligible SenderEligibility) (matching string, args []any) {
	operator, pattern, metadata := senderMatch(value)
	participant, participantArgs := senderCondition(operator, pattern, metadata, lower, fold, eligible)
	envelope := senderEnvelope(operator, lower)
	if metadata && index != nil {
		if recipientIDs, participantIDs, arg, ok := index(normalizeAddr(value)); ok {
			participant = `p2.id IN (` + participantIDs + `) AND ` + participant
			participantArgs = append([]any{arg}, participantArgs...)
			// Participant names cover relayed rows in the last arm; the second covers the rest.
			name := fold("COALESCE(mr2.display_name, '')") + ` LIKE ` + fold("?") + ` ESCAPE '\'`
			participantName := eligible.wrap(fold("COALESCE(p2.display_name, '')")+` LIKE `+fold("?")+` ESCAPE '\'`, "p2.display_name", "name")
			// A recorded From name is eligible through its participant, so
			// that comparison joins the participant row when eligibility applies.
			rows := `SELECT mr2.message_id FROM ` + recipients + ` mr2 WHERE mr2.id IN (` + recipientIDs + `) AND mr2.recipient_type = 'from' AND ((mr2.is_relayed AND ` + envelope + `) OR ` + name + `)`
			if eligible != nil {
				rows = `SELECT mr2.message_id FROM ` + recipients + ` mr2 LEFT JOIN ` + participants + ` p2 ON p2.id = mr2.participant_id WHERE mr2.id IN (` + recipientIDs + `) AND mr2.recipient_type = 'from' AND ((mr2.is_relayed AND ` + envelope + `) OR ` + eligible.wrap(name, "mr2.display_name", "name") + `)`
			}
			matching = rows + `
UNION ` + senderParticipantRows(recipients, participants, participant) + `
UNION SELECT mr2.message_id FROM ` + recipients + ` mr2 WHERE mr2.recipient_type = 'from' AND mr2.is_relayed
  AND mr2.participant_id IN (SELECT p2.id FROM ` + participants + ` p2 WHERE p2.id IN (` + participantIDs + `) AND ` + participantName + `)`
			args = append([]any{arg, pattern, pattern}, participantArgs...)
			args = append(args, arg, pattern)
			matching, args = senderDirect(matching, args, messages, recipients, participants, participant, participantArgs)
			return senderSavedArms(matching, args, messages, recipients, participants, senderSaved(metadata, saved, fold, eligible), pattern)
		}
	}
	matching = `SELECT mr2.message_id FROM ` + recipients + ` mr2 WHERE mr2.recipient_type = 'from' AND mr2.is_relayed AND ` + envelope + ` UNION ` + senderParticipantRows(recipients, participants, participant)
	args = append([]any{pattern}, participantArgs...)
	if metadata {
		matching += ` UNION SELECT mr2.message_id FROM ` + recipients + ` mr2 JOIN ` + participants + ` p2 ON p2.id = mr2.participant_id WHERE mr2.recipient_type = 'from' AND ` + senderHeader(fold, eligible)
		args = append(args, pattern, pattern)
	}
	matching, args = senderDirect(matching, args, messages, recipients, participants, participant, participantArgs)
	return senderSavedArms(matching, args, messages, recipients, participants, senderSaved(metadata, saved, fold, eligible), pattern)
}

// senderParticipantRows selects the non-relayed From rows of matching participants.
func senderParticipantRows(recipients, participants, participant string) string {
	return `SELECT mr2.message_id FROM ` + recipients + ` mr2 WHERE mr2.recipient_type = 'from'
  AND mr2.participant_id IN (SELECT p2.id FROM ` + participants + ` p2 WHERE ` + participant + `) AND NOT mr2.is_relayed`
}

// senderDirect adds messages whose direct sender matches and that record no relay.
func senderDirect(matching string, args []any, messages, recipients, participants, participant string, participantArgs []any) (string, []any) {
	matching += ` UNION SELECT ms.id FROM ` + messages + ` ms WHERE ms.sender_id IN (SELECT p2.id FROM ` + participants + ` p2 WHERE ` + participant + `)` + ` AND ` + identityindex.RelayAbsentExpr("ms.id", recipients)
	return matching, append(args, participantArgs...)
}

// senderSavedArms adds the messages whose sender matches by saved name. These
// stay apart from the participant condition: joined to it by OR, PostgreSQL
// checks every sender instead of starting from the matching participants. It
// binds the name pattern twice.
func senderSavedArms(matching string, args []any, messages, recipients, participants, savedName, pattern string) (string, []any) {
	if savedName == "" {
		return matching, args
	}
	matching += ` UNION SELECT mr2.message_id FROM ` + recipients + ` mr2 WHERE mr2.recipient_type = 'from'
  AND mr2.participant_id IN (SELECT p2.id FROM ` + participants + ` p2 WHERE ` + savedName + `)`
	return senderDirect(matching, append(args, pattern), messages, recipients, participants, savedName, []any{pattern})
}

// senderEnvelope compares the address a relayed From row recorded.
func senderEnvelope(operator string, lower func(string) string) string {
	if operator == "=" {
		return "LOWER(mr2.email_address) = ?"
	}
	if operator == "dotted" {
		return dottedAddressSQL("mr2.email_address", lower)
	}
	return lower("COALESCE((mr2.email_address), '')") + ` LIKE ? ESCAPE '\'`
}

// senderSaved matches the saved person name of a participant p2 unless p2 has
// a name of its own that may be shown. It binds the name pattern, and is ""
// when value is not a name fragment or saved is unset.
func senderSaved(metadata bool, saved string, fold func(string) string, eligible SenderEligibility) string {
	if !metadata || saved == "" {
		return ""
	}
	return `(p2.id IN (SELECT saved_name.participant_id FROM ` + saved + ` saved_name WHERE ` +
		fold("COALESCE(saved_name.display_name, '')") + ` LIKE ` + fold("?") + ` ESCAPE '\') AND NOT ` + eligible.wrap(`COALESCE(TRIM(p2.display_name), '') <> ''`, "p2.display_name", "name") + `)`
}

// senderHeader matches the From name a message recorded or its participant's name.
func senderHeader(fold func(string) string, eligible SenderEligibility) string {
	return `(` + eligible.wrap(fold("COALESCE(mr2.display_name, '')")+` LIKE `+fold("?")+` ESCAPE '\'`, "mr2.display_name", "name") + ` OR ` +
		eligible.wrap(fold("COALESCE(p2.display_name, '')")+` LIKE `+fold("?")+` ESCAPE '\'`, "p2.display_name", "name") + `)`
}
