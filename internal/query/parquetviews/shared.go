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
