package parquetviews

import (
	"cmp"
	"fmt"
	"strings"

	"go.kenn.io/msgvault/internal/identityindex"
)

// Analytics dataset names. Each is both the Parquet subdirectory under
// analyticsDir and the view/probe key for that dataset's optional columns.
const (
	DatasetMessages                 = "messages"
	DatasetSources                  = "sources"
	DatasetParticipants             = "participants"
	DatasetParticipantIdentifiers   = "participant_identifiers"
	DatasetConversations            = "conversations"
	DatasetConversationParticipants = "conversation_participants"
	DatasetOwnerParticipants        = "owner_participants"
	DatasetPersonDisplayNames       = "person_display_names"
	DatasetParticipantClusters      = "participant_clusters"
	DatasetMessageRecords           = "message_records"
	MessageTypeDimension            = "message_type"
)

// DirectSenderNameExpr labels the direct sender participant p of a cache view.
func DirectSenderNameExpr() string {
	return "COALESCE(NULLIF(p.display_name, ''), " + identityindex.ParticipantIdentifierExpr("p", "") + ", '')"
}

// RecipientNameExpr returns the SQL expression for a from/to label tied to a
// specific message_recipients row. Prefers mr.display_name (per-message Gmail
// "From: Bob <...>" override) and otherwise falls through to the participant's
// own name, phone, or email. Empty strings count as missing — iMessage rows
// land in message_recipients with an empty (non-NULL) display_name, so a
// plain COALESCE would let that empty value mask the backfilled contact name
// on the participant. mrAlias/pAlias are the message_recipients and
// participants table aliases (typically "mr" and "p"). saved adds expressions
// tried after the participant's name, for readers of the archive, whose
// participant rows do not carry saved person names.
func RecipientNameExpr(mrAlias, pAlias string, saved ...string) string {
	names := append([]string{
		"NULLIF(TRIM(" + mrAlias + ".display_name), '')",
		"NULLIF(TRIM(" + pAlias + ".display_name), '')",
	}, saved...)
	return fmt.Sprintf(
		"COALESCE(%s, NULLIF(%s.phone_number, ''), NULLIF(%s, ''), %s, '')",
		strings.Join(names, ", "), pAlias, identityindex.SenderAddressExpr(mrAlias, pAlias), identityindex.ParticipantIdentifierExpr(pAlias, ""),
	)
}

// SavedNameParticipantsSQL gives each participant without a name of its own the
// saved person name from the person_display_names relation. own_display_name
// keeps the participant's own.
func SavedNameParticipantsSQL(participants, personNames string) string {
	// CASE trims own names only for the few participants with a saved name.
	return `SELECT base.* REPLACE (CASE WHEN saved_name.name IS NULL THEN base.display_name
			WHEN COALESCE(TRIM(base.display_name), '') = '' THEN saved_name.name
			ELSE base.display_name END AS display_name),
		base.display_name AS own_display_name
	FROM (` + participants + `) base
	LEFT JOIN (SELECT participant_id, TRIM(display_name) AS name FROM ` + personNames + `
		WHERE TRIM(display_name) <> '') saved_name ON saved_name.participant_id = base.id`
}

// ChatTitleSQL is identityindex.DirectChatTitleExpr for a cache conversations
// relation. participants must come from SavedNameParticipantsSQL over
// personNames. It joins from the participants with saved names, because a
// lookup per conversation scans every participant. A conversation is iMessage
// when its messages are, because the dataset records no source.
func ChatTitleSQL(conversations, participants, personNames, conversationParticipants, messages, sources string) string {
	return `SELECT c.* REPLACE (COALESCE(saved_title.name, c.title) AS title)
	FROM ` + conversations + ` c LEFT JOIN (
		SELECT titled.id, arg_min(member.display_name, member.id) AS name
		FROM (SELECT id, display_name, phone_number, email_address FROM ` + participants + `
			WHERE id IN (SELECT participant_id FROM ` + personNames + `)
			  AND COALESCE(TRIM(own_display_name), '') = '' AND COALESCE(TRIM(display_name), '') <> '') member
		JOIN ` + conversationParticipants + ` cp_title ON cp_title.participant_id = member.id
		JOIN ` + conversations + ` titled ON titled.id = cp_title.conversation_id
		WHERE titled.conversation_type = 'direct_chat' AND ` + identityindex.HandleTitleExpr("titled", "member") + `
		  AND titled.id IN (SELECT m_title.conversation_id FROM ` + messages + ` m_title
			WHERE m_title.source_id IN (SELECT id FROM ` + sources + ` WHERE source_type = 'apple_messages'))
		GROUP BY titled.id
	) saved_title ON saved_title.id = c.id`
}

var foldBound = map[string]string{"?": "msgvault_fold(?)"}

// foldColumn calls Go only for values with a non-ASCII byte.
const foldColumn = "CASE WHEN strlen(x) = length(x) THEN lower(x) ELSE msgvault_fold(x) END"

// FoldExpression builds accent-insensitive DuckDB SQL for a column or bound parameter.
func FoldExpression(c string) string {
	return cmp.Or(foldBound[c], strings.ReplaceAll(foldColumn, "x", c))
}
