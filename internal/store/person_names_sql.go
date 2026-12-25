package store

import (
	"context"

	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/sourcescope"
)

// savedNameScope withholds saved names from a caller with a source scope: a
// profile joins what all accounts know and what the owner wrote.
func savedNameScope(ctx context.Context) string {
	if sourcescope.Restricted(ctx) {
		return " AND 1=0"
	}
	return ""
}

// SavedSenderNamesSQL relates each participant of a saved person to that
// person's name, for search.SenderLookup. It is empty for a caller with a
// source scope.
func SavedSenderNamesSQL(ctx context.Context) string {
	return `(SELECT binding.participant_id, person.display_name
		FROM person_participants binding JOIN persons person ON person.id = binding.person_id
		WHERE 1=1` + savedNameScope(ctx) + `)`
}

// PersonNameSQL returns the saved name of the person a participant belongs to,
// or NULL. A caller with a source scope gets NULL.
func PersonNameSQL(ctx context.Context, participantID string) string {
	return personNameSQL(participantID, savedNameScope(ctx))
}

// personNameSQL is PersonNameSQL with the caller's scope predicate. Exports pass
// none: they name an author by the saved person for every caller.
func personNameSQL(participantID, scope string) string {
	return `(SELECT NULLIF(TRIM(person_name.display_name), '')
		FROM person_participants person_binding JOIN persons person_name ON person_name.id = person_binding.person_id
		WHERE person_binding.participant_id = ` + participantID + scope + `)`
}

// ChatTitleSQL returns the title to show for the conversations row conv. A direct
// chat titled with the phone number or email of a member who has no name of
// their own that may be shown takes that member's saved person name.
func ChatTitleSQL(ctx context.Context, conv string) string {
	title := conv + `.title`
	saved := PersonNameSQL(ctx, "p_title.id")
	return `CASE WHEN ` + conv + `.conversation_type = 'direct_chat' THEN COALESCE((
		SELECT ` + saved + ` FROM conversation_participants cp_title
		JOIN participants p_title ON p_title.id = cp_title.participant_id
		WHERE cp_title.conversation_id = ` + conv + `.id
		  AND ` + identityindex.HandleTitleExpr(conv, "p_title") + `
		  AND (COALESCE(TRIM(p_title.display_name), '') = '' OR NOT ` + FullParticipantNameWhere("p_title.id", "p_title.display_name") + `)
		  AND ` + saved + ` IS NOT NULL
		ORDER BY p_title.id LIMIT 1), ` + title + `) ELSE ` + title + ` END`
}
