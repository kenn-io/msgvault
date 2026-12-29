package dbschema

import "fmt"

// PersonSweepRecipientRolePredicate selects the same recipient roles as personscope.
// Both journal triggers use literal row aliases in place of bind arguments.
func PersonSweepRecipientRolePredicate(recipientType string) string {
	return fmt.Sprintf("LOWER(%s) IN ('from', 'to', 'cc', 'bcc')", recipientType)
}

func personSweepRecipientRoleChangeKindSQL(oldType, newType string) string {
	oldAuthoritative := fmt.Sprintf("COALESCE(%s, FALSE)",
		PersonSweepRecipientRolePredicate(oldType))
	newAuthoritative := fmt.Sprintf("COALESCE(%s, FALSE)",
		PersonSweepRecipientRolePredicate(newType))
	return fmt.Sprintf(`CASE WHEN (%s) = (%s) THEN 'upsert' ELSE 'scope' END`,
		oldAuthoritative, newAuthoritative)
}

func personSweepRecipientRoleChangeEffectSQL(oldType, newType string) string {
	oldAuthoritative := fmt.Sprintf("COALESCE(%s, FALSE)",
		PersonSweepRecipientRolePredicate(oldType))
	newAuthoritative := fmt.Sprintf("COALESCE(%s, FALSE)",
		PersonSweepRecipientRolePredicate(newType))
	return fmt.Sprintf(`CASE WHEN NOT (%s) AND (%s) THEN 'scope-relinked'
		WHEN (%s) AND NOT (%s) THEN 'scope-unlinked'
		ELSE 'source-edited' END`, oldAuthoritative, newAuthoritative,
		oldAuthoritative, newAuthoritative)
}

func personSweepDirectionEvidenceValuesSQL(messageID, isFromMe, senderID string) string {
	return fmt.Sprintf(`(%s = TRUE OR %s IS NOT NULL OR EXISTS (
		SELECT 1 FROM message_recipients known_from
		WHERE known_from.message_id = %s
		  AND LOWER(known_from.recipient_type) = 'from'))`, isFromMe, senderID, messageID)
}

func PersonSweepRosterPredicateSQL(personID string) string {
	return personSweepRosterPredicateValuesSQL(
		"m.id", "m.is_from_me", "m.sender_id",
		"c.conversation_type", personID,
	)
}

func personSweepRosterPredicateValuesSQL(
	messageID, isFromMe, senderID, conversationType, personID string,
) string {
	directionEvidence := personSweepDirectionEvidenceValuesSQL(messageID, isFromMe, senderID)
	return fmt.Sprintf(`(
		(LOWER(COALESCE(%s, '')) = 'direct_chat'
		 AND %s
		 AND NOT EXISTS (
			 SELECT 1 FROM person_participants sender_person
			 WHERE sender_person.person_id = %s
			   AND (sender_person.participant_id = %s OR (
				 %s IS NULL AND EXISTS (
					 SELECT 1 FROM message_recipients scoped_sender
					 WHERE scoped_sender.message_id = %s
					   AND LOWER(scoped_sender.recipient_type) = 'from'
					   AND scoped_sender.participant_id = sender_person.participant_id)))))
		OR (LOWER(COALESCE(%s, '')) <> 'direct_chat' OR NOT %s))`,
		conversationType, directionEvidence, personID, senderID,
		senderID, messageID, conversationType, directionEvidence)
}
