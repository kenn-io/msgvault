package docbank

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/personscope"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store/dbcore"
	"go.kenn.io/msgvault/internal/store/docbank/ledger"
	"go.kenn.io/msgvault/internal/store/messagefilter"
)

// ListMediaSearchOccurrences reads the complete live population for a
// destination. Like default lexical search, it leaves out cold rooms.
func (s *Store) ListMediaSearchOccurrences(ctx context.Context, destination string, scope *personscope.Scope) ([]MessageMediaOccurrence, error) {
	return s.listMessageOccurrenceRows(ctx, destination, 0, scope, true)
}

// MediaSearchLocalGaps counts audio that has no current mapping to search.
func (s *Store) MediaSearchLocalGaps(ctx context.Context, destination string, scope *personscope.Scope) (unavailable int, err error) {
	where := ""
	args := []any{destination}
	if scope != nil {
		predicate, values := personscope.MessagePredicate(*scope, "m", "cv")
		where = " AND (" + predicate + ")"
		args = append(args, values...)
	}
	err = s.db.QueryRowContext(ctx, s.db.Rebind(`
		SELECT COUNT(*)
		FROM attachments a
		JOIN messages m ON m.id = a.message_id
		JOIN conversations cv ON cv.id = m.conversation_id
		JOIN sources src ON src.id = m.source_id
		WHERE `+(messagefilter.LiveM+" AND "+messagefilter.FullMessageWhere("m"))+` AND `+messageRecordingAudio("")+`
		  AND NOT EXISTS (SELECT 1 FROM beeper_media_occurrences o
		    WHERE o.destination_key = ? AND o.retention_state <> 'revoked'
		      AND o.source_type = src.source_type AND o.source_identifier = src.identifier
		      AND o.source_message_id = m.source_message_id
		      AND o.source_conversation_id = COALESCE(cv.source_conversation_id, '')
		      AND o.source_attachment_id = COALESCE(a.source_attachment_id, '')
		      AND o.source_part_key = COALESCE(NULLIF(a.source_part_key, ''), NULLIF(a.source_attachment_id, ''), src.source_type || ':unknown')
		      AND o.source_sha256 = a.content_hash AND `+ledger.MediaEligible+`)`+where), args...).Scan(&unavailable)
	if err != nil {
		err = fmt.Errorf("read media search gaps: %w", err)
	}
	return
}

// DocumentSearchOccurrence links one delivered version to a visible attachment.
type DocumentSearchOccurrence struct {
	VersionID       string
	AttachmentID    int64
	MessageID       int64
	ConversationID  int64
	Filename        string
	ContainingTitle string
	OccurredAt      *time.Time
}

func (s *Store) documentSearchAttachmentMatch() string {
	hashMatch, pathMatch := docbankAttachmentMatch("matched", "d.content_hash")
	attachmentIDs := `SELECT matched.id FROM attachments matched
 WHERE ` + hashMatch + `
 UNION ALL SELECT matched.id FROM attachments matched
 WHERE ` + pathMatch
	if s.db.IsPostgreSQL() {
		return `a.id = ANY(ARRAY(` + attachmentIDs + `))`
	}
	return `a.id IN (` + attachmentIDs + `)`
}

func documentSearchMessageWhere(scope *personscope.Scope) (string, []any) {
	// Document search follows default lexical search and leaves out cold rooms.
	where := messagefilter.LiveM + " AND " + messagefilter.FullMessageWhere("m")
	var args []any
	if scope != nil {
		predicate, values := personscope.MessagePredicate(*scope, "m", "cv")
		where += " AND (" + predicate + ")"
		args = append(args, values...)
	}
	return where, args
}

// documentSearchRows shares attachment eligibility, visibility, and person scope.
func (s *Store) documentSearchRows(destination string, scope *personscope.Scope, deliveryFilter string, deliveryArgs []any) (string, string, []any) {
	args := append([]any{destination}, deliveryArgs...)
	visible, scopeArgs := documentSearchMessageWhere(scope)
	// Materialize indexed receipt matches before applying message visibility.
	// Otherwise PostgreSQL can start with messages and repeat the delivery scan.
	with := `WITH delivered_attachments AS MATERIALIZED (
 SELECT d.version_id, a.id AS attachment_id, a.message_id, COALESCE(a.filename,'') AS filename
 FROM docbank_attachment_deliveries d
 JOIN attachments a ON ` + s.documentSearchAttachmentMatch() + `
 WHERE d.destination_key = ? AND d.state = 'delivered'
 AND (` + deliveryFilter + `) AND ` + docbankAttachmentEligibleWhere() + `)`
	query := `
 FROM delivered_attachments d
 JOIN messages m ON m.id = d.message_id
 JOIN conversations cv ON cv.id = m.conversation_id
 WHERE ` + visible
	args = append(args, scopeArgs...)
	return with, query, args
}

// Docbank detects document formats from bytes, including generic or absent
// MIME types. Include image OCR and interpretation renditions, but exclude recordings.
const documentSearchFormats = `d.mime_type NOT LIKE 'audio/%'
 AND d.mime_type NOT LIKE 'video/%'`

// Processing remains document-only; search can also read existing image renditions.
const documentSearchDelivered = `d.state = 'delivered' AND d.mime_type NOT LIKE 'image/%' AND ` + documentSearchFormats

func (s *Store) documentSearchVisible() string {
	// Materialize eligible receipt matches before applying message visibility.
	// Otherwise PostgreSQL can scan every attachment of a message for each receipt.
	visible := `WITH matching_attachments AS MATERIALIZED (
 SELECT a.message_id FROM attachments a
 WHERE ` + s.documentSearchAttachmentMatch() + ` AND ` + docbankAttachmentEligibleWhere() + `)
 SELECT 1 FROM matching_attachments a
 JOIN messages m ON m.id = a.message_id
 JOIN conversations cv ON cv.id = m.conversation_id
	 WHERE ` + messagefilter.LiveM
	// OFFSET keeps PostgreSQL's visibility check correlated to each receipt.
	return `EXISTS (` + visible + ` LIMIT 1 OFFSET 0)`
}

// HasVisibleDocumentSearchVersion reports whether destination has at least one
// visible delivered document or image attachment.
func (s *Store) HasVisibleDocumentSearchVersion(ctx context.Context, destination string) (bool, error) {
	visible := `WITH matching_attachments AS MATERIALIZED (
 SELECT a.message_id FROM attachments a
 WHERE ` + s.documentSearchAttachmentMatch() + ` AND ` + docbankAttachmentEligibleWhere() + `)
 SELECT 1 FROM matching_attachments a
 JOIN messages m ON m.id = a.message_id
 JOIN conversations cv ON cv.id = m.conversation_id
 WHERE ` + messagefilter.LiveM + ` AND ` + messagefilter.FullMessageWhere("m")
	query := `SELECT EXISTS (
 SELECT 1 FROM docbank_attachment_deliveries d
 WHERE d.destination_key = ? AND d.state = 'delivered'
 AND (` + documentSearchFormats + `)
 AND EXISTS (` + visible + ` LIMIT 1 OFFSET 0)
 LIMIT 1)`
	var found bool
	if err := s.db.QueryRowContext(ctx, s.db.Rebind(query), destination).Scan(&found); err != nil {
		return false, fmt.Errorf("check visible document search versions: %w", err)
	}
	return found, nil
}

func (s *Store) documentSearchVersionsQuery(destination string, scope *personscope.Scope) (string, []any) {
	if scope != nil {
		visible, scopeArgs := documentSearchMessageWhere(scope)
		fileHash := `LOWER(COALESCE(NULLIF(a.content_hash,''), SUBSTR(a.storage_path,4)))`
		query := `WITH scoped_messages AS MATERIALIZED (
 SELECT m.id, COALESCE(m.sent_at,m.received_at,m.internal_date) AS occurred_at
 FROM messages m
 JOIN conversations cv ON cv.id = m.conversation_id
 WHERE ` + visible + `
)
 SELECT d.version_id
 FROM scoped_messages m
 JOIN attachments a ON a.message_id = m.id
 JOIN docbank_attachment_deliveries d
  ON d.destination_key = ? AND d.content_hash = ` + fileHash + ` AND d.state = 'delivered'
  AND (` + documentSearchFormats + `)
 WHERE ` + docbankAttachmentEligibleWhere() + `
 GROUP BY d.version_id
 ORDER BY MAX(` + dbcore.TimeKey(s.db.IsPostgreSQL(), "m.occurred_at") + `) DESC NULLS LAST, d.version_id`
		return query, append(scopeArgs, destination)
	}
	with, query, args := s.documentSearchRows(destination, nil, documentSearchFormats, nil)
	return with + ` SELECT d.version_id` + query + ` GROUP BY d.version_id ORDER BY MAX(` + dbcore.TimeKey(s.db.IsPostgreSQL(), "COALESCE(m.sent_at,m.received_at,m.internal_date)") + `) DESC NULLS LAST, d.version_id`, args
}

// DocumentSearchVersions returns visible delivered document versions, newest message first.
func (s *Store) DocumentSearchVersions(ctx context.Context, destination string, scope *personscope.Scope) ([]string, error) {
	query, args := s.documentSearchVersionsQuery(destination, scope)
	rows, err := s.db.QueryContext(ctx, s.db.Rebind(query), args...)
	if err != nil {
		return nil, fmt.Errorf("list document search versions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var versions []string
	for rows.Next() {
		var version string
		if err := rows.Scan(&version); err != nil {
			return nil, fmt.Errorf("scan document search version: %w", err)
		}
		versions = append(versions, version)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return versions, nil
}

// DocumentSearchOccurrences maps hit versions to their current visible attachments.
// Each version returns at most limit+1 rows so callers can detect truncation.
func (s *Store) DocumentSearchOccurrences(ctx context.Context, destination string, scope *personscope.Scope, versionIDs []string, limit int) ([]DocumentSearchOccurrence, error) {
	var result []DocumentSearchOccurrence
	if len(versionIDs) == 0 {
		return result, nil
	}
	versionArgs := make([]any, len(versionIDs))
	for i, id := range versionIDs {
		versionArgs[i] = id
	}
	with, query, args := s.documentSearchRows(destination, scope, `d.version_id IN (?`+strings.Repeat(",?", len(versionIDs)-1)+`) AND (`+documentSearchFormats+`)`, versionArgs)
	query = with + `, duplicates AS (
 SELECT d.version_id, d.attachment_id, m.id AS message_id, cv.id AS conversation_id,
 d.filename, ` + containingTitleMCVSQL + ` AS containing_title,
 COALESCE(m.sent_at,m.received_at,m.internal_date) AS occurred_at,
 ROW_NUMBER() OVER (PARTITION BY d.version_id, m.id ORDER BY d.attachment_id) AS duplicate_rank` + query + `
 ), ranked AS (SELECT *,
 ROW_NUMBER() OVER (PARTITION BY version_id ORDER BY occurred_at DESC NULLS LAST, attachment_id) AS occurrence_rank FROM duplicates WHERE duplicate_rank = 1
 ) SELECT version_id, attachment_id, message_id, conversation_id, filename, containing_title, occurred_at
 FROM ranked WHERE occurrence_rank <= ? ORDER BY occurred_at DESC NULLS LAST, attachment_id`
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx, s.db.Rebind(query), args...)
	if err != nil {
		return nil, fmt.Errorf("list document search occurrences: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var o DocumentSearchOccurrence
		var date sqliteutil.NullableTimestamp
		if err := rows.Scan(&o.VersionID, &o.AttachmentID, &o.MessageID, &o.ConversationID, &o.Filename, &o.ContainingTitle, &date); err != nil {
			return nil, fmt.Errorf("scan document search occurrence: %w", err)
		}
		o.OccurredAt = date.Ptr()
		result = append(result, o)
	}
	return result, rows.Err()
}
