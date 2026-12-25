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
// participants table aliases (typically "mr" and "p").
func RecipientNameExpr(mrAlias, pAlias string) string {
	return fmt.Sprintf(
		"COALESCE(NULLIF(TRIM(%s.display_name), ''), NULLIF(TRIM(%s.display_name), ''), NULLIF(%s.phone_number, ''), NULLIF(%s, ''), %s, '')",
		mrAlias, pAlias, pAlias, identityindex.SenderAddressExpr(mrAlias, pAlias), identityindex.ParticipantIdentifierExpr(pAlias, ""),
	)
}

var foldBound = map[string]string{"?": "msgvault_fold(?)"}

// foldColumn calls Go only for values with a non-ASCII byte.
const foldColumn = "CASE WHEN strlen(x) = length(x) THEN lower(x) ELSE msgvault_fold(x) END"

// FoldExpression builds accent-insensitive DuckDB SQL for a column or bound parameter.
func FoldExpression(c string) string {
	return cmp.Or(foldBound[c], strings.ReplaceAll(foldColumn, "x", c))
}

const whatsappChatNameAgg = "CASE WHEN MIN(n.name) = MAX(n.name) THEN MIN(n.name) ELSE MIN(n.name) || ', ' || MAX(n.name) END"

// WhatsAppChatNamesSQL returns (conversation_id, name) for untitled direct
// WhatsApp chats, omitting the owner matching the source account identifier.
func WhatsAppChatNamesSQL(chats, members, participants, nameExpr string) string {
	return fmt.Sprintf(`
		SELECT n.conversation_id, %s AS name
		FROM (
			SELECT c.conversation_id, %s AS name
			FROM (%s) c
			JOIN %s cp ON cp.conversation_id = c.conversation_id
			JOIN %s p ON p.id = cp.participant_id
			WHERE COALESCE(p.phone_number, '') = '' OR p.phone_number <> COALESCE(c.account, '')
		) n
		WHERE n.name <> ''
		GROUP BY n.conversation_id
	`, whatsappChatNameAgg, nameExpr, chats, members, participants)
}

// WhatsAppChatNameSubquerySQL returns a scalar subquery for one direct
// WhatsApp chat's name, correlated on convIDExpr and accountExpr.
func WhatsAppChatNameSubquerySQL(convIDExpr, accountExpr, members, participants, nameExpr string) string {
	return fmt.Sprintf(`
		SELECT %s
		FROM (
			SELECT %s AS name
			FROM %s cp
			JOIN %s p ON p.id = cp.participant_id
			WHERE cp.conversation_id = %s
			  AND (COALESCE(p.phone_number, '') = '' OR p.phone_number <> COALESCE(%s, ''))
		) n
		WHERE n.name <> ''
	`, whatsappChatNameAgg, nameExpr, members, participants, convIDExpr, accountExpr)
}
