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

// ChatTitleSQL returns the title to show for the conversations row conv.
func ChatTitleSQL(conv string) string {
	return identityindex.DirectChatTitleExpr(conv, identityindex.ChatTitleSources{
		ConversationParticipants: "conversation_participants",
		Participants:             "participants",
		OwnName:                  "p_title.display_name",
		SavedName:                PersonNameSQL("p_title.id"),
		IMessage: `EXISTS (SELECT 1 FROM sources s_title WHERE s_title.id = ` + conv +
			`.source_id AND s_title.source_type = 'apple_messages')`,
	})
}
