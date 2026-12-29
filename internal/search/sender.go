package search

import (
	"strings"

	"go.kenn.io/msgvault/internal/identityindex"
)

// Me denotes the archive owner in sender and recipient filters.
const Me = "me"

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

// RecipientAddressMatch matches one to:, cc:, or bcc: value against a participant.
// Only the literal Me token selects owners. Fold address text after that check.
func RecipientAddressMatch(value string, lower func(string) string, alias string, owners func() string, eligible SenderEligibility) (string, []any) {
	if value == Me {
		return alias + ".id IN (" + owners() + ")", nil
	}
	column := alias + ".email_address"
	value = strings.ToLower(value)
	condition, pattern, ok := DottedAddressMatch(column, value, lower)
	if !ok {
		if address, err := ParseAccountAddress(value); err == nil {
			condition, pattern = "LOWER("+column+") = ?", address
		} else {
			condition, pattern = "LOWER("+column+`) LIKE ? ESCAPE '\'`, "%"+escapeLike(value)+"%"
		}
	}
	if eligible != nil {
		condition += " AND " + eligible(alias, column, "email")
	}
	return condition, []any{pattern}
}

// DottedAddressMatch matches a whole local part or domain, never a subdomain.
// Pass a trusted SQL column expression and a lowercase value.
func DottedAddressMatch(column, value string, lower func(string) string) (condition, pattern string, ok bool) {
	if strings.HasPrefix(value, "@") {
		return lower("COALESCE("+column+", '')") + ` LIKE ? ESCAPE '\'`, "%" + escapeLike(value), true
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

// SenderReadsEveryRow reports whether no index serves a from: value because it is
// a domain or a whole dotted local part, which match inside the stored address.
func SenderReadsEveryRow(value string) bool {
	operator, _, metadata := senderMatch(value)
	return operator != "=" && !metadata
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
// For from:me only the outer condition is available. Otherwise both forms
// bind identical arguments so adaptive search can switch between them.
// Callers supply trusted table references and the outer message alias.
func SenderLookup(value string, lower, fold func(string) string, messages, recipients, participants, alias string, owners func() string, eligible SenderEligibility) (condition, matching string, args []any) {
	if value == Me {
		matching, args = SenderMatching(value, lower, fold, messages, recipients, participants, owners, nil, eligible)
		return SenderCondition(value, alias, matching), "", args
	}
	operator, pattern, metadata := senderMatch(value)
	participant, _ := senderCondition(operator, pattern, metadata, lower, fold, eligible)
	envelope := senderEnvelope(participants, operator, value, lower)
	condition = `(EXISTS (SELECT 1 FROM ` + recipients + ` mr2 WHERE mr2.message_id = ` + alias + `.id AND mr2.recipient_type = 'from' AND ` + envelope + `) OR EXISTS (SELECT 1 FROM ` + recipients + ` mr2 JOIN ` + participants + ` p2 ON p2.id = mr2.participant_id
  WHERE mr2.message_id = ` + alias + `.id AND mr2.recipient_type = 'from' AND ` + participant + ` AND NOT mr2.is_relayed)`
	if metadata {
		condition += ` OR EXISTS (SELECT 1 FROM ` + recipients + ` mr2 JOIN ` + participants + ` p2 ON p2.id = mr2.participant_id WHERE mr2.message_id = ` + alias + `.id AND mr2.recipient_type = 'from' AND ` + senderHeader(fold, eligible) + `)`
	}
	condition += ` OR EXISTS (SELECT 1 FROM ` + participants + ` p2 WHERE p2.id = ` + alias + `.sender_id AND ` + participant + `)` + ` AND ` + identityindex.RelayAbsentExpr(alias+".id", recipients) + `)`
	matching, args = SenderMatching(value, lower, fold, messages, recipients, participants, owners, nil, eligible)
	return condition, matching, args
}

// SenderCondition combines identity matches with the current message's sent mark for me.
func SenderCondition(value, alias, matching string) string {
	condition := alias + ".id IN (" + matching + ")"
	if value == Me {
		return "(COALESCE(" + alias + ".is_from_me, FALSE) OR " + condition + ")"
	}
	return condition
}

// SenderMatching returns the message ids matching sender identities, as a union
// for "m.id IN (...)". With a nil index it binds SenderLookup's arguments.
// A name fragment otherwise compares every From row's envelope address and
// header name and every participant; an index that serves the fragment
// restricts those comparisons to its candidates.
func SenderMatching(value string, lower, fold func(string) string, messages, recipients, participants string, owners func() string, index SenderIndex, eligible SenderEligibility) (matching string, args []any) {
	if value == Me {
		participant := "p2.id IN (" + owners() + ")"
		matching = senderRows(recipients, participants, "mr2.is_relayed AND LOWER(mr2.email_address) IN (SELECT LOWER(p2.email_address) FROM "+participants+" p2 WHERE "+participant+")", participant)
		return senderDirect(matching, nil, messages, recipients, participants, participant, nil)
	}
	operator, pattern, metadata := senderMatch(value)
	participant, participantArgs := senderCondition(operator, pattern, metadata, lower, fold, eligible)
	if metadata && index != nil {
		if recipientIDs, participantIDs, arg, ok := index(normalizeAddr(value)); ok {
			participant = `p2.id IN (` + participantIDs + `) AND ` + participant
			participantArgs = append([]any{arg}, participantArgs...)
			// Participant names cover relayed rows in the last arm; the second covers the rest.
			name := fold("COALESCE(mr2.display_name, '')") + ` LIKE ` + fold("?") + ` ESCAPE '\'`
			participantName := eligible.wrap(fold("COALESCE(p2.display_name, '')")+` LIKE `+fold("?")+` ESCAPE '\'`, "p2.display_name", "name")
			// Check only indexed candidates. Relayed rows need no participant.
			envelope := senderEnvelopeLike("p2.id IS NOT NULL AND COALESCE(p2.email_address, '') = ''", lower)
			rows := `SELECT mr2.message_id FROM ` + recipients + ` mr2 LEFT JOIN ` + participants + ` p2 ON p2.id = mr2.participant_id WHERE mr2.id IN (` + recipientIDs + `) AND mr2.recipient_type = 'from' AND (` + envelope + ` OR ` + eligible.wrap(name, "mr2.display_name", "name") + `)`
			matching = rows + `
UNION ` + senderParticipantRows(recipients, participants, participant) + `
UNION SELECT mr2.message_id FROM ` + recipients + ` mr2 WHERE mr2.recipient_type = 'from' AND mr2.is_relayed
  AND mr2.participant_id IN (SELECT p2.id FROM ` + participants + ` p2 WHERE p2.id IN (` + participantIDs + `) AND ` + participantName + `)`
			args = append([]any{arg, pattern, pattern}, participantArgs...)
			args = append(args, arg, pattern)
			return senderDirect(matching, args, messages, recipients, participants, participant, participantArgs)
		}
	}
	envelope := senderEnvelope(participants, operator, value, lower)
	matching = senderRows(recipients, participants, envelope, participant)
	args = append([]any{pattern}, participantArgs...)
	if metadata {
		matching += ` UNION SELECT mr2.message_id FROM ` + recipients + ` mr2 JOIN ` + participants + ` p2 ON p2.id = mr2.participant_id WHERE mr2.recipient_type = 'from' AND ` + senderHeader(fold, eligible)
		args = append(args, pattern, pattern)
	}
	return senderDirect(matching, args, messages, recipients, participants, participant, participantArgs)
}

// senderRows selects From rows by the recorded address, else by participant.
func senderRows(recipients, participants, envelope, participant string) string {
	return `SELECT mr2.message_id FROM ` + recipients + ` mr2 WHERE mr2.recipient_type = 'from' AND ` + envelope + ` UNION ` + senderParticipantRows(recipients, participants, participant)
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

// senderEnvelope compares the address a From row recorded.
func senderEnvelope(participants, operator, value string, lower func(string) string) string {
	if operator == "=" {
		return "(mr2.is_relayed OR " + MissingEmail(participants, "mr2.participant_id") +
			") AND mr2.email_address IS NOT NULL AND TRIM(mr2.email_address) <> '' AND LOWER(TRIM(mr2.email_address)) = ?"
	}
	missing := MissingEmailSet(participants, "mr2.participant_id")
	if condition, _, ok := DottedAddressMatch("TRIM(mr2.email_address)", normalizeAddr(value), lower); ok {
		return "(mr2.is_relayed OR " + missing + ") AND " + condition
	}
	return senderEnvelopeLike(missing, lower)
}

func senderEnvelopeLike(missing string, lower func(string) string) string {
	return "(mr2.is_relayed OR " + missing +
		") AND " + lower("COALESCE(TRIM(mr2.email_address), '')") + ` LIKE ? ESCAPE '\'`
}

// senderHeader matches the From name a message recorded or its participant's name.
func senderHeader(fold func(string) string, eligible SenderEligibility) string {
	return `(` + eligible.wrap(fold("COALESCE(mr2.display_name, '')")+` LIKE `+fold("?")+` ESCAPE '\'`, "mr2.display_name", "name") + ` OR ` +
		eligible.wrap(fold("COALESCE(p2.display_name, '')")+` LIKE `+fold("?")+` ESCAPE '\'`, "p2.display_name", "name") + `)`
}

// MissingEmail checks whether the participant needs the message's stored address.
func MissingEmail(participants, id string) string {
	return `EXISTS (SELECT 1 FROM ` + participants + ` p_missing WHERE p_missing.id = ` + id + ` AND COALESCE(p_missing.email_address, '') = '')`
}

// MissingEmailSet lets broad searches collect participants without email once.
func MissingEmailSet(participants, id string) string {
	return id + ` IN (SELECT id FROM ` + participants + ` WHERE COALESCE(email_address, '') = '')`
}
