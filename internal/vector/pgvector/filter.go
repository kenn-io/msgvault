//go:build pgvector

package pgvector

import (
	"fmt"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/sqldialect"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
)

// escapeLikeSubject escapes SQL LIKE special characters so they match
// literally. Mirrors the sqlitevec helper of the same name.
func escapeLikeSubject(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

// buildPGFilterClauses builds the list of SQL WHERE clauses (without
// leading "AND") that restrict a query to messages matching the
// structured filter. Each value is bound via the supplied bind closure,
// which appends the value to the caller's args slice and returns the
// matching $N placeholder.
//
// The returned slice never contains the live-message predicate; callers
// are expected to prepend that themselves (filterExistsClause and
// filteredChunkAndMessageCount seed it from store.LiveMessagesWhere;
// applyFilterClauses uses it inline).
func buildPGFilterClauses(f vector.Filter, bind func(any) string, eligible search.SenderEligibility) []string {
	clauses := search.CandidateConditionsBound(f.AccountScopes, f.ParticipantGroups, f.DomainGroups, "m", bind)
	if len(f.MessageIDs) > 0 {
		clauses = append(clauses, fmt.Sprintf("m.id = ANY(%s::bigint[])", bind(int64Array(f.MessageIDs))))
	}

	if len(f.SourceIDs) > 0 {
		clauses = append(clauses, fmt.Sprintf("m.source_id = ANY(%s::bigint[])", bind(int64Array(f.SourceIDs))))
	}
	if scope := f.ConversationScope.Condition("m."); scope != "" {
		clauses = append(clauses, scope)
	}
	if len(f.ConversationIDs) > 0 {
		clauses = append(clauses, fmt.Sprintf("m.conversation_id = ANY(%s::bigint[])", bind(int64Array(f.ConversationIDs))))
	}
	if len(f.MessageTypes) > 0 {
		var exact []string
		includeLegacyEmail := false
		for _, value := range f.MessageTypes {
			if strings.EqualFold(value, "email") {
				includeLegacyEmail = true
			} else {
				exact = append(exact, value)
			}
		}
		var parts []string
		if len(exact) > 0 {
			parts = append(parts, fmt.Sprintf("m.message_type = ANY(%s::text[])", bind(textArray(exact))))
		}
		if includeLegacyEmail {
			parts = append(parts, fmt.Sprintf(
				"(m.message_type = %s OR m.message_type IS NULL OR m.message_type = '')", bind("email")))
		}
		clauses = append(clauses, "("+strings.Join(parts, " OR ")+")")
	}
	for _, term := range f.SenderTerms {
		predicate, _, senderArgs := search.SenderLookup(term, (&store.PostgreSQLDialect{}).UnicodeLowerExpression, (&store.PostgreSQLDialect{}).FoldExpression, "messages", "message_recipients", "participants", "m", savedSenderNames(eligible), eligible)
		for _, arg := range senderArgs {
			predicate = strings.Replace(predicate, "?", bind(arg), 1)
		}
		clauses = append(clauses, predicate)
	}
	if f.SenderDomain != "" {
		clauses = append(clauses, search.SenderDomainCondition(bind(f.SenderDomain), eligible))
	}
	for _, group := range f.SenderGroups {
		if len(group) == 0 {
			continue
		}
		clauses = append(clauses, fmt.Sprintf(
			`EXISTS (
				SELECT 1 FROM message_recipients mr
				 WHERE mr.message_id = m.id
				   AND mr.recipient_type = 'from'
				   AND mr.participant_id = ANY(%s::bigint[])
			)`, bind(int64Array(group))))
	}
	for _, group := range f.SenderExactGroups {
		if len(group) == 0 {
			continue
		}
		ids := bind(int64Array(group))
		clauses = append(clauses, fmt.Sprintf(
			`((m.sender_id = ANY(%[1]s::bigint[]) AND %[2]s) OR EXISTS (
				SELECT 1 FROM message_recipients mr
				 WHERE mr.message_id = m.id
				   AND mr.recipient_type = 'from'
				   AND NOT mr.is_relayed
				   AND mr.participant_id = ANY(%[1]s::bigint[])
			))`, ids, identityindex.RelayAbsentExpr("m.id", "message_recipients")))
	}
	for _, group := range f.RecipientAnyGroups {
		if len(group) == 0 {
			continue
		}
		clauses = append(clauses, fmt.Sprintf(
			`EXISTS (
				SELECT 1 FROM message_recipients mr
				 WHERE mr.message_id = m.id
				   AND mr.recipient_type IN ('to', 'cc', 'bcc')
				   AND mr.participant_id = ANY(%s::bigint[])
			)`, bind(int64Array(group))))
	}
	appendRecipientGroups := func(recipientType string, groups [][]int64) {
		for _, ids := range groups {
			if len(ids) == 0 {
				continue
			}
			clauses = append(clauses, fmt.Sprintf(
				`EXISTS (
				SELECT 1 FROM message_recipients mr
				 WHERE mr.message_id = m.id
				   AND mr.recipient_type = '%s'
				   AND mr.participant_id = ANY(%s::bigint[])
			)`, recipientType, bind(int64Array(ids))))
		}
	}
	appendRecipientGroups("to", f.ToGroups)
	appendRecipientGroups("cc", f.CcGroups)
	appendRecipientGroups("bcc", f.BccGroups)

	for _, ids := range f.LabelGroups {
		if len(ids) == 0 {
			continue
		}
		clauses = append(clauses, fmt.Sprintf(
			`EXISTS (SELECT 1 FROM message_labels ml
			          WHERE ml.message_id = m.id
			            AND ml.label_id = ANY(%s::bigint[]))`,
			bind(int64Array(ids))))
	}

	if f.HasAttachment != nil {
		clauses = append(clauses, "m.has_attachments = "+bind(*f.HasAttachment))
	}
	clauses = append(clauses, search.DateConditions(f.After, f.Before, f.TimedAfter, f.TimedBefore, "m.sent_at", true, func(t time.Time) string {
		return bind(t)
	})...)
	if f.LargerThan != nil {
		clauses = append(clauses, "m.size_estimate > "+bind(*f.LargerThan))
	}
	if f.SmallerThan != nil {
		clauses = append(clauses, "m.size_estimate < "+bind(*f.SmallerThan))
	}
	for _, term := range f.SubjectSubstrings {
		clauses = append(clauses, fmt.Sprintf(
			(&store.PostgreSQLDialect{}).FoldExpression("m.subject")+` LIKE %s ESCAPE '\'`,
			(&store.PostgreSQLDialect{}).FoldExpression(bind("%"+escapeLikeSubject(term)+"%"))))
	}
	for _, filename := range f.FilenameSubstrings {
		clauses = append(clauses, fmt.Sprintf(`EXISTS (SELECT 1 FROM attachments fa WHERE fa.message_id = m.id AND `+(&store.PostgreSQLDialect{}).FoldExpression("fa.filename")+` LIKE %s ESCAPE '\')`, (&store.PostgreSQLDialect{}).FoldExpression(bind("%"+escapeLikeSubject(filename)+"%"))))
	}
	for _, term := range f.ListIDSubstrings {
		clauses = append(clauses, fmt.Sprintf(
			`LOWER(m.list_id) LIKE LOWER(%s) ESCAPE '\'`,
			bind("%"+escapeLikeSubject(term)+"%")))
	}
	for _, group := range f.ListIDExactGroups {
		if len(group) == 0 {
			continue
		}
		parts := make([]string, len(group))
		for i, listID := range group {
			parts[i] = fmt.Sprintf("LOWER(m.list_id) = LOWER(%s)", bind(listID))
		}
		clauses = append(clauses, "("+strings.Join(parts, " OR ")+")")
	}
	if f.ListID != "" {
		clauses = append(clauses, fmt.Sprintf(
			"LOWER(m.list_id) = LOWER(%s)", bind(f.ListID)))
	}

	if !f.Exclude.IsEmpty() {
		clauses = append(clauses, buildPGExclusionClauses(f.Exclude, bind, eligible)...)
	}

	return clauses
}

func buildPGExclusionClauses(excl vector.FilterExclusions, bind func(any) string, eligible search.SenderEligibility) []string {
	var clauses []string
	if len(excl.ConversationIDs) > 0 {
		clauses = append(clauses, fmt.Sprintf("(m.conversation_id IS NULL OR NOT (m.conversation_id = ANY(%s::bigint[])))", bind(int64Array(excl.ConversationIDs))))
	}
	if len(excl.MessageTypes) > 0 {
		var exact []string
		includeLegacyEmail := false
		for _, value := range excl.MessageTypes {
			if strings.EqualFold(value, "email") {
				includeLegacyEmail = true
			} else {
				exact = append(exact, value)
			}
		}
		var parts []string
		if len(exact) > 0 {
			parts = append(parts, fmt.Sprintf("COALESCE(m.message_type, '') = ANY(%s::text[])", bind(textArray(exact))))
		}
		if includeLegacyEmail {
			parts = append(parts, fmt.Sprintf(
				"(m.message_type = %s OR m.message_type IS NULL OR m.message_type = '')", bind("email")))
		}
		clauses = append(clauses, "NOT ("+strings.Join(parts, " OR ")+")")
	}
	for _, term := range excl.SenderTerms {
		predicate, _, senderArgs := search.SenderLookup(term, (&store.PostgreSQLDialect{}).UnicodeLowerExpression, (&store.PostgreSQLDialect{}).FoldExpression, "messages", "message_recipients", "participants", "m", savedSenderNames(eligible), eligible)
		for _, arg := range senderArgs {
			predicate = strings.Replace(predicate, "?", bind(arg), 1)
		}
		clauses = append(clauses, "NOT ("+predicate+")")
	}
	appendExcludeRecipientGroups := func(recipientType string, groups [][]int64) {
		for _, ids := range groups {
			if len(ids) == 0 {
				continue
			}
			clauses = append(clauses, fmt.Sprintf(
				`NOT EXISTS (
				SELECT 1 FROM message_recipients mr
				 WHERE mr.message_id = m.id
				   AND mr.recipient_type = '%s'
				   AND mr.participant_id = ANY(%s::bigint[])
			)`, recipientType, bind(int64Array(ids))))
		}
	}
	appendExcludeRecipientGroups("to", excl.ToGroups)
	appendExcludeRecipientGroups("cc", excl.CcGroups)
	appendExcludeRecipientGroups("bcc", excl.BccGroups)

	for _, ids := range excl.LabelGroups {
		if len(ids) == 0 {
			continue
		}
		clauses = append(clauses, fmt.Sprintf(
			`NOT EXISTS (SELECT 1 FROM message_labels ml
			          WHERE ml.message_id = m.id
			            AND ml.label_id = ANY(%s::bigint[]))`,
			bind(int64Array(ids))))
	}
	if excl.HasAttachment != nil && *excl.HasAttachment {
		clauses = append(clauses, "NOT COALESCE(m.has_attachments, FALSE)")
	}
	if excl.After != nil {
		clauses = append(clauses, "(m.sent_at IS NULL OR m.sent_at < "+bind(*excl.After)+")")
	}
	if excl.Before != nil {
		clauses = append(clauses, "(m.sent_at IS NULL OR m.sent_at >= "+bind(*excl.Before)+")")
	}
	if excl.LargerThan != nil {
		clauses = append(clauses, "(m.size_estimate IS NULL OR m.size_estimate <= "+bind(*excl.LargerThan)+")")
	}
	if excl.SmallerThan != nil {
		clauses = append(clauses, "(m.size_estimate IS NULL OR m.size_estimate >= "+bind(*excl.SmallerThan)+")")
	}
	for _, term := range excl.SubjectSubstrings {
		clauses = append(clauses, fmt.Sprintf(
			`NOT (`+(&store.PostgreSQLDialect{}).FoldExpression("COALESCE(m.subject, '')")+` LIKE %s ESCAPE '\')`,
			(&store.PostgreSQLDialect{}).FoldExpression(bind("%"+escapeLikeSubject(term)+"%"))))
	}
	for _, filename := range excl.FilenameSubstrings {
		clauses = append(clauses, fmt.Sprintf(`NOT EXISTS (SELECT 1 FROM attachments fa WHERE fa.message_id = m.id AND `+(&store.PostgreSQLDialect{}).FoldExpression("COALESCE(fa.filename, '')")+` LIKE %s ESCAPE '\')`, (&store.PostgreSQLDialect{}).FoldExpression(bind("%"+escapeLikeSubject(filename)+"%"))))
	}
	for _, term := range excl.ListIDSubstrings {
		clauses = append(clauses, fmt.Sprintf(
			`NOT (LOWER(COALESCE(m.list_id, '')) LIKE LOWER(%s) ESCAPE '\')`,
			bind("%"+escapeLikeSubject(term)+"%")))
	}
	clauses = append(clauses, search.ExcludedAccountConditionsBound(search.Exclusions{
		AccountAddrs:  excl.AccountAddrs,
		ReceivedAddrs: excl.ReceivedAddrs,
	}, "m", bind)...)
	if len(excl.TextTerms) > 0 {
		clauses = append(clauses, sqldialect.PostgreSQLSearchExcludeClauses(excl.TextTerms, false, bind)...)
	}
	return clauses
}

// buildPGFilterFragment converts buildPGFilterClauses output into the
// " AND ..." string appended after an existing WHERE predicate. Returns
// "" when the filter is empty so callers can safely concatenate.
func buildPGFilterFragment(f vector.Filter, bind func(any) string, eligible search.SenderEligibility) string {
	clauses := buildPGFilterClauses(f, bind, eligible)
	if len(clauses) == 0 {
		return ""
	}
	return " AND " + strings.Join(clauses, " AND ")
}

// savedSenderNames lets sender names match saved persons when eligibility
// marks a policy-aware archive, which has them.
func savedSenderNames(eligible search.SenderEligibility) string {
	if eligible == nil {
		return ""
	}
	return store.SavedSenderNamesSQL
}
