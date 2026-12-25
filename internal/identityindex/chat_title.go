package identityindex

// ChatTitleSources names what DirectChatTitleExpr reads. OwnName and SavedName
// are expressions over the member row p_title, and IMessage is a predicate over
// the conversation.
type ChatTitleSources struct {
	ConversationParticipants string
	Participants             string
	OwnName                  string
	SavedName                string
	IMessage                 string
}

// DirectChatTitleExpr returns the title of conversation conv. An iMessage direct
// chat titled with the phone number or email of a member who has no name of
// their own takes that member's saved person name.
func DirectChatTitleExpr(conv string, src ChatTitleSources) string {
	title := conv + `.title`
	return `CASE WHEN ` + conv + `.conversation_type = 'direct_chat' THEN COALESCE((
		SELECT ` + src.SavedName + ` FROM ` + src.ConversationParticipants + ` cp_title
		JOIN ` + src.Participants + ` p_title ON p_title.id = cp_title.participant_id
		WHERE cp_title.conversation_id = ` + conv + `.id
		  AND COALESCE(TRIM(` + src.OwnName + `), '') = ''
		  AND ` + HandleTitleExpr(conv, "p_title") + `
		  AND ` + src.SavedName + ` IS NOT NULL
		  AND ` + src.IMessage + `
		ORDER BY p_title.id LIMIT 1), ` + title + `) ELSE ` + title + ` END`
}

// HandleTitleExpr reports whether conversation conv is titled with participant
// p's phone number or email address.
func HandleTitleExpr(conv, p string) string {
	title := conv + `.title`
	return `(` + title + ` = NULLIF(` + p + `.phone_number, '') OR LOWER(` + title + `) = LOWER(NULLIF(` + p + `.email_address, '')))`
}
