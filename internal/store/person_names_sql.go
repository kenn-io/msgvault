package store

import "go.kenn.io/msgvault/internal/identityindex"

// SavedSenderNamesSQL relates each participant of a saved person to that
// person's name, for search.SenderLookup.
const SavedSenderNamesSQL = `(SELECT binding.participant_id, person.display_name
	FROM person_participants binding JOIN persons person ON person.id = binding.person_id)`

// PersonNameSQL returns the saved name of the person a participant belongs to,
// or NULL.
func PersonNameSQL(participantID string) string {
	return `(SELECT NULLIF(TRIM(person_name.display_name), '')
		FROM person_participants person_binding JOIN persons person_name ON person_name.id = person_binding.person_id
		WHERE person_binding.participant_id = ` + participantID + `)`
}

// ChatTitleSQL returns the title to show for the conversations row conv. A direct
// chat titled with the phone number or email of a member who has no name of
// their own takes that member's saved person name.
func ChatTitleSQL(conv string) string {
	title := conv + `.title`
	saved := PersonNameSQL("p_title.id")
	return `CASE WHEN ` + conv + `.conversation_type = 'direct_chat' THEN COALESCE((
		SELECT ` + saved + ` FROM conversation_participants cp_title
		JOIN participants p_title ON p_title.id = cp_title.participant_id
		WHERE cp_title.conversation_id = ` + conv + `.id
		  AND COALESCE(TRIM(p_title.display_name), '') = ''
		  AND ` + identityindex.HandleTitleExpr(conv, "p_title") + `
		  AND ` + saved + ` IS NOT NULL
		ORDER BY p_title.id LIMIT 1), ` + title + `) ELSE ` + title + ` END`
}
