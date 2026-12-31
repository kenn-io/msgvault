// Package ledger shares receipt reads and occurrence projections with archive queries.
package ledger

import (
	"fmt"
	"strings"

	"go.kenn.io/msgvault/internal/mediadelivery"
	"go.kenn.io/msgvault/internal/store/messagefilter"
)

const AttachmentHashedBytes = `(length(COALESCE(a.content_hash, '')) = 64
	  AND COALESCE(a.storage_path, '') <> '')`

// AttachmentBytesArchived requires a positive size for audio processing. The mirror also accepts empty files.
const AttachmentBytesArchived = `(` + AttachmentHashedBytes + ` AND COALESCE(a.size, 0) > 0)`

var docbankAliasProviders = []string{"slack", "discord"}

var docbankAliasProvider = func() string {
	var aliases []string
	for _, provider := range docbankAliasProviders {
		aliases = append(aliases, fmt.Sprintf("SUBSTR(a.source_attachment_id,1,%d)='%s:'", len(provider)+1, provider))
	}
	return "(" + strings.Join(aliases, " OR ") + ")"
}()

var HashlessProviderAliasBytes = `(COALESCE(a.content_hash, '') = ''
	  AND COALESCE(a.storage_path, '') <> ''
	  AND ` + docbankAliasProvider + `)`

// HashlessProviderAlias needs dbcore.CASPathHash to verify its storage path.
var HashlessProviderAlias = `(` + HashlessProviderAliasBytes + ` AND COALESCE(a.size, 0) > 0)`

// MediaEligible is the shared provider, capture and role predicate. It
// assumes a (attachments), m (messages), cv (conversations) and src (sources).
// Merge-preserved copies retain old provider attachment references and are
// archive evidence rather than current media occurrences. Archives older than
// attachment_state leave it NULL on stored Beeper audio.
const MediaEligible = AttachmentBytesArchived + `
	  AND NOT EXISTS (SELECT 1 FROM source_merge_preserved_attachments spa WHERE spa.attachment_id = a.id)
	  AND COALESCE(src.source_type, '') <> ''
	  AND COALESCE(src.identifier, '') <> ''
	  AND COALESCE(m.source_message_id, '') <> ''
	  AND (
		(src.source_type = 'beeper'
		  AND COALESCE(a.attachment_state, '') IN ('', 'stored')
		  AND COALESCE(a.media_type, '') IN ('audio', 'voice_note')
		  AND COALESCE(a.attachment_role, 'unknown') = 'standalone')
		OR (src.source_type <> 'beeper'
		  AND COALESCE(NULLIF(a.source_part_key, ''), a.source_attachment_id, '') <> ''
		  AND COALESCE(cv.source_conversation_id, '') <> ''
		  AND COALESCE(a.attachment_state, '') IN ('', 'stored')
		  AND COALESCE(a.attachment_role, 'unknown') IN ('standalone', 'unknown'))
	  )`

// TupleJoin follows occurrence row o by stable source tuple, including historical deliveries.
var TupleJoin = `
	JOIN sources src ON src.source_type = o.source_type AND src.identifier = o.source_identifier
	JOIN messages m ON m.source_id = src.id AND m.source_message_id = o.source_message_id
	JOIN conversations cv ON cv.id = m.conversation_id
	JOIN attachments a ON a.message_id = m.id
	WHERE COALESCE(cv.source_conversation_id, '') = o.source_conversation_id
	  AND COALESCE(a.source_attachment_id, '') = o.source_attachment_id
	  AND COALESCE(NULLIF(a.source_part_key, ''), NULLIF(a.source_attachment_id, ''), src.source_type || ':unknown') = o.source_part_key`

var CurrentJoin = TupleJoin + `
	  AND a.content_hash = o.source_sha256
	  AND ` + MediaEligible + `
	  AND ` + messagefilter.LiveM

func OccurrenceColumns(alias string) string {
	columns := []string{"destination_key", "occurrence_ref", "revision", "source_type",
		"source_identifier", "source_conversation_id", "source_message_id", "source_attachment_id",
		"source_part_key", "source_row_id", "message_id", "attachment_id", "source_sha256",
		"byte_length", "raw_hash", "transcript_sha256", "language", "occurrence_json",
		"request_filename", "request_mime_type", "retention_operation_id", "retention_state",
		"next_action_at", "error_code", "vault_uid", "source_id", "source_version_id",
		"content_version_id", "occurrence_id", "coverage_state", "processing_key"}
	for i := range columns {
		columns[i] = alias + "." + columns[i]
	}
	return strings.Join(columns, ", ")
}

// NextActionIndex is next_action_at's position in the column list.
const NextActionIndex = 22

func OccurrenceScanTargets(m *mediadelivery.Mapping) []any {
	return []any{&m.DestinationKey, &m.OccurrenceRef, &m.Revision, &m.SourceType,
		&m.SourceIdentifier, &m.SourceConversationID, &m.SourceMessageID, &m.SourceAttachmentID,
		&m.SourcePartKey, &m.LocalSourceID, &m.MessageID, &m.AttachmentID, &m.SourceSHA256,
		&m.ByteLength, &m.RawHash, &m.TranscriptSHA256, &m.Language, &m.OccurrenceJSON,
		&m.Filename, &m.MIMEType, &m.RetentionOperationID, &m.RetentionState,
		nil, &m.ErrorCode, &m.VaultUID, &m.DocbankSourceID, &m.SourceVersionID,
		&m.ContentVersionID, &m.DocbankOccurrenceID, &m.CoverageState, &m.ProcessingKey}
}
