package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"sort"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store/dbcore"
	"go.kenn.io/msgvault/internal/store/rawmessage"
	"go.kenn.io/msgvault/internal/store/sqltrace"
)

// DuplicateGroupKey identifies a group of messages sharing the same
// RFC822 Message-ID. Lightweight return type for the store layer.
type DuplicateGroupKey struct {
	RFC822MessageID string
	Count           int
}

// ErrRFC822StorageFormCollision means two requested duplicate-group keys
// expand to the same stored Message-ID representation.
var ErrRFC822StorageFormCollision = errors.New("RFC822 Message-ID storage form collision")

// ErrRFC822IDBackfillPlanChanged means the archive no longer matches the
// exact RFC822 Message-ID derivation plan the user confirmed.
var ErrRFC822IDBackfillPlanChanged = errors.New(
	"RFC822 Message-ID derivation plan changed; rerun deduplicate to review the current plan",
)

// rfc822CanonicalIndexName is the canonical Message-ID/source covering index
// used by duplicate discovery. SQLite's production query names it explicitly:
// without that choice the cost-based planner prefers idx_messages_source for a
// scoped query and rebuilds a temporary GROUP BY B-tree, defeating the
// expression index this path exists to use.
const rfc822CanonicalIndexName = "idx_messages_rfc822_message_id_canonical"

// DuplicateMessageRow holds metadata needed to select the survivor in a
// duplicate group. Lightweight return type for the store layer.
type DuplicateMessageRow struct {
	ConversationID   int64
	ID               int64
	SourceID         int64
	SourceType       string
	SourceIdentifier string
	SourceMessageID  string
	ArchiveOnly      bool
	MetadataQuality  int
	Subject          string
	SentAt           time.Time
	ArchivedAt       time.Time
	HasRawMIME       bool
	PayloadBytes     int64
	AttachmentCount  int
	HasAttachments   bool
	LabelCount       int
	IsFromMe         bool
	HasSentLabel     bool // true if the message has a Sent label or role
	IsDraft          bool // true if the message is an unsent draft
	// Raw From: address with original case preserved. The dedup engine
	// normalizes via NormalizeIdentifierForCompare for identity-match
	// sent detection, which is case-insensitive for email shapes and
	// case-sensitive for synthetic identifiers (Matrix MXIDs, chat
	// handles).
	FromEmail string
}

// DuplicateContent is the parsed content that decides whether two messages with
// the same Message-ID are copies of one email.
type DuplicateContent struct {
	Text, HTML  string
	Attachments []DuplicateAttachment
}

// DuplicateAttachment is one attachment. ContentHash is empty if the archive does
// not have its bytes.
type DuplicateAttachment struct {
	ContentHash, MimeType string
}

// DuplicateContentContext loads the parsed content of one message. It leaves out
// images that msgvault downloaded later, because they are not part of the email.
func (s *Store) DuplicateContentContext(ctx context.Context, messageID int64) (DuplicateContent, error) {
	var content DuplicateContent
	err := s.db.QueryRowContext(ctx, s.Rebind(`SELECT COALESCE(body_text, ''), COALESCE(body_html, '')
		FROM message_bodies WHERE message_id = ?`), messageID).Scan(&content.Text, &content.HTML)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return DuplicateContent{}, fmt.Errorf("read body of message %d: %w", messageID, err)
	}
	rows, err := s.db.QueryContext(ctx, s.Rebind(`SELECT COALESCE(content_hash, ''), COALESCE(mime_type, '')
		FROM attachments WHERE message_id = ? AND COALESCE(source_attachment_id, '') NOT LIKE 'remote-image:%'`), messageID)
	if err != nil {
		return DuplicateContent{}, fmt.Errorf("read attachments of message %d: %w", messageID, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var attachment DuplicateAttachment
		if err := rows.Scan(&attachment.ContentHash, &attachment.MimeType); err != nil {
			return DuplicateContent{}, fmt.Errorf("scan attachment of message %d: %w", messageID, err)
		}
		content.Attachments = append(content.Attachments, attachment)
	}
	if err := rows.Err(); err != nil {
		return DuplicateContent{}, fmt.Errorf("read attachments of message %d: %w", messageID, err)
	}
	return content, nil
}

// MergeResult holds the counts from a MergeDuplicates operation.
type MergeResult struct {
	LabelsTransferred int
	RawMIMEBackfilled int
}

// ContentHashCandidate holds message metadata for raw-MIME hash scans.
// Only email MIME payloads (raw_format = 'mime') are eligible; non-MIME
// formats such as Google Voice HTML or ICS are excluded.
type ContentHashCandidate struct {
	ID               int64
	SourceID         int64
	SourceType       string
	SourceIdentifier string
	SourceMessageID  string
	ArchiveOnly      bool
	MetadataQuality  int
	Subject          string
	SentAt           time.Time
	ArchivedAt       time.Time
	PayloadBytes     int64
	AttachmentCount  int
	HasAttachments   bool
	LabelCount       int
	IsFromMe         bool
	HasSentLabel     bool
	IsDraft          bool
	FromEmail        string
}

type DedupedBatchCount struct {
	ID    string
	Count int64
}

type rfc822IDBackfillItem struct {
	MessageID       int64
	SourceID        int64
	RFC822MessageID string
	RawInputSHA256  [sha256.Size]byte
}

type RFC822IDBackfillPlan struct {
	Candidates int64
	Ready      int64
	Failed     int64
	digest     string
}

func (p RFC822IDBackfillPlan) Digest() string {
	return p.digest
}

// rfc822IDBackfillDigest incrementally binds the exact executable derivation
// stream without retaining it. Items are added in message-ID order by both
// PlanRFC822IDBackfill and ApplyRFC822IDBackfill. Finalization binds the item
// count separately so empty, truncated, and extended streams cannot compare
// equal even though the count is not known when streaming begins.
type rfc822IDBackfillDigest struct {
	items hash.Hash
	count int64
}

func newRFC822IDBackfillDigest() *rfc822IDBackfillDigest {
	return &rfc822IDBackfillDigest{items: sha256.New()}
}

func (d *rfc822IDBackfillDigest) Add(item rfc822IDBackfillItem) {
	writeRFC822IDBackfillInt64(d.items, item.MessageID)
	writeRFC822IDBackfillInt64(d.items, item.SourceID)
	writeRFC822IDBackfillBytes(d.items, []byte(item.RFC822MessageID))
	writeRFC822IDBackfillBytes(d.items, item.RawInputSHA256[:])
	d.count++
}

func (d *rfc822IDBackfillDigest) Sum() string {
	const version = "msgvault-rfc822-id-backfill-plan-v2"
	digest := sha256.New()
	writeRFC822IDBackfillBytes(digest, []byte(version))
	writeRFC822IDBackfillInt64(digest, d.count)
	writeRFC822IDBackfillBytes(digest, d.items.Sum(nil))
	return hex.EncodeToString(digest.Sum(nil))
}

func writeRFC822IDBackfillInt64(dst hash.Hash, value int64) {
	_ = binary.Write(dst, binary.BigEndian, value)
}

func writeRFC822IDBackfillBytes(dst hash.Hash, value []byte) {
	writeRFC822IDBackfillInt64(dst, int64(len(value)))
	_, _ = dst.Write(value)
}

func rfc822IDBackfillRawFingerprint(
	rawData []byte, rawFormat string, compression sql.NullString,
) [sha256.Size]byte {
	digest := sha256.New()
	writeRFC822IDBackfillBytes(digest, rawData)
	writeRFC822IDBackfillBytes(digest, []byte(rawFormat))
	if compression.Valid {
		_, _ = digest.Write([]byte{1})
		writeRFC822IDBackfillBytes(digest, []byte(compression.String))
	} else {
		_, _ = digest.Write([]byte{0})
	}
	var fingerprint [sha256.Size]byte
	copy(fingerprint[:], digest.Sum(nil))
	return fingerprint
}

func rfc822MessageIDStorageForms(id string) []string {
	if id == "" {
		return nil
	}

	// Mirror FindDuplicatesByRFC822ID's dialect expression exactly. SQLite
	// groups BLOB bytes so embedded NUL remains ordinary data; PostgreSQL TEXT
	// rejects NUL. Both unwrap <id> only when id's edge bytes are not brackets
	// or an ASCII space. Trimming or UTF-8 repair here would make fetch disagree
	// with discovery.
	forms := []string{id}
	first, last := id[0], id[len(id)-1]
	if first != '<' && first != '>' && first != ' ' &&
		last != '<' && last != '>' && last != ' ' {
		forms = append(forms, "<"+id+">")
	}
	return forms
}

// findDuplicatesByRFC822IDQuery builds the exact SQL statement and bind
// arguments FindDuplicatesByRFC822ID executes. It exists so the query-plan
// regression tests can EXPLAIN the production statement rather than a copy
// that would silently drift from it — the GROUP BY expression must match the
// idx_messages_rfc822_message_id_canonical expression index byte for byte.
func (s *Store) findDuplicatesByRFC822IDQuery(ctx context.Context, sourceIDs []int64) (string, []any, error) {
	useCanonicalIndex := false
	if len(sourceIDs) > 0 && !s.IsPostgreSQL() {
		var err error
		useCanonicalIndex, err = s.sqliteIndexExists(ctx, s.db, rfc822CanonicalIndexName)
		if err != nil {
			return "", nil, fmt.Errorf("check canonical rfc822 index: %w", err)
		}
	}
	canonicalID := s.dialect.RFC822CanonicalIDExpr("rfc822_message_id")
	from := "messages"
	if len(sourceIDs) > 0 && useCanonicalIndex {
		// SQLite otherwise estimates the equality lookup through
		// idx_messages_source as cheaper, then sorts every scoped row into a
		// temporary GROUP BY B-tree. The canonical/source index is ordered for
		// grouping and covers the source filter, so select it for the exact
		// production shape. PostgreSQL has no INDEXED BY syntax and retains its
		// cost-based choice.
		from += " INDEXED BY " + rfc822CanonicalIndexName
	}
	query := `
		SELECT ` + canonicalID + `, COUNT(*) AS cnt
		FROM ` + from + `
		WHERE rfc822_message_id IS NOT NULL
		  AND rfc822_message_id != ''
		  AND ` + canonicalID + ` != ''
		  AND ` + LiveMessagesWhere("", true)
	var args []any
	if len(sourceIDs) > 0 {
		placeholders := make([]string, len(sourceIDs))
		for i, id := range sourceIDs {
			placeholders[i] = "?"
			args = append(args, id)
		}
		query += " AND source_id IN (" + strings.Join(placeholders, ",") + ")"
	}
	query += `
		GROUP BY ` + canonicalID + `
		HAVING COUNT(*) > 1`
	return query, args, nil
}

func (s *Store) FindDuplicatesByRFC822ID(ctx context.Context, sourceIDs ...int64) ([]DuplicateGroupKey, error) {
	query, args, err := s.findDuplicatesByRFC822IDQuery(ctx, sourceIDs)
	if err != nil {
		return nil, err
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("find duplicates by rfc822 id: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var groups []DuplicateGroupKey
	for rows.Next() {
		var g DuplicateGroupKey
		if err := rows.Scan(&g.RFC822MessageID, &g.Count); err != nil {
			return nil, err
		}
		groups = append(groups, g)
	}
	return groups, rows.Err()
}

type DuplicateConversationMessage struct {
	ID, ConversationID int64
	SentAt             sql.NullTime
}

// DuplicateConversationMessages includes live messages without duplicates in the selected conversations.
func (s *Store) DuplicateConversationMessages(ctx context.Context, ids []int64, sourceIDs ...int64) ([]DuplicateConversationMessage, error) {
	query := `SELECT m.id, m.conversation_id, m.sent_at FROM messages m WHERE ` + LiveMessagesWhere("m", true)
	var args []any
	if len(sourceIDs) > 0 {
		filter, sources := dbcore.InClause("m.source_id", sourceIDs)
		query += " AND " + filter
		args = sources
	}
	scope, scopeArgs := s.incomingScopeClause(ctx, "m.id", "m.source_id")
	query += scope + " AND m.conversation_id IN (%s)"
	var out []DuplicateConversationMessage
	err := queryInChunksContext(ctx, s.db, ids, append(args, scopeArgs...), query, func(rows *sqltrace.Rows) error {
		var m DuplicateConversationMessage
		if err := rows.Scan(&m.ID, &m.ConversationID, &m.SentAt); err != nil {
			return err
		}
		out = append(out, m)
		return nil
	})
	return out, err
}

// dedupSentLabelConditionSQL matches labels that identify a Sent copy across
// Gmail, IMAP/MS Mail (system_role = 'sent'), and file imports (Maildir, mbox,
// PST, EMLX).
const dedupSentLabelConditionSQL = `(
	l.source_label_id = 'SENT'
	OR l.system_role = '` + LabelSystemRoleSent + `'
	OR UPPER(l.name) IN ('SENT', 'SENT ITEMS', 'SENT MESSAGES', 'SENT MAIL')
	OR UPPER(l.name) LIKE '%/SENT'
	OR UPPER(l.name) LIKE '%/SENT ITEMS'
	OR UPPER(l.name) LIKE '%/SENT MESSAGES'
	OR UPPER(l.name) LIKE '%/SENT MAIL'
)`

// dedupDraftLabelConditionSQL matches labels that identify a draft copy across
// Gmail, IMAP/MS Mail (system_role = 'drafts'), and file imports (Maildir,
// mbox, PST, EMLX).
func dedupDraftLabelConditionSQL(alias string) string {
	return `(` + alias + `.system_role = '` + LabelSystemRoleDrafts + `'
		OR UPPER(` + alias + `.source_label_id) IN ('DRAFT', 'DRAFTS')
		OR UPPER(` + alias + `.name) IN ('DRAFT', 'DRAFTS')
		OR UPPER(` + alias + `.name) LIKE '%/DRAFT'
		OR UPPER(` + alias + `.name) LIKE '%/DRAFTS')`
}

// copyMergedNonDraftLabelsSQL copies labels from a hidden duplicate onto a
// non-draft survivor without transferring draft labels, so merging a hidden
// draft cannot reclassify a non-draft survivor (such as a sent copy recognized
// only by its sender address) as a draft. Unrelated labels still transfer and
// the hidden draft retains its draft labels as history.
var copyMergedNonDraftLabelsSQL = copyMergedLabelsBodySQL + `
 AND NOT EXISTS (
 SELECT 1 FROM labels l_draft
 WHERE l_draft.id = ml.label_id AND ` + dedupDraftLabelConditionSQL("l_draft") + `)
 ON CONFLICT (message_id, label_id) DO NOTHING`

// dedupHasSentSQL reports whether message alias m has Sent evidence (a Sent
// label/role or saved IMAP Sent-folder origin) and is not explicitly unsent.
func dedupHasSentSQL(dialect Dialect, m string) string {
	return `CASE WHEN COALESCE(` + m + `.is_sent, TRUE) AND (
		` + imapContentOriginSQL(dialect, m) + ` = 'sent'
		OR EXISTS (
			SELECT 1 FROM message_labels ml2
			JOIN labels l ON l.id = ml2.label_id
			WHERE ml2.message_id = ` + m + `.id
			  AND ` + dedupSentLabelConditionSQL + `
		)
	) THEN 1 ELSE 0 END AS has_sent_label`
}

// dedupDraftSQL identifies unsent drafts across synced providers and file
// imports (Maildir .Drafts folder and D flag, mbox/PST/EMLX Drafts folders,
// and saved IMAP Drafts-folder history). Confirmed sent evidence overrides
// draft-folder/label evidence so a Sent survivor that previously inherited
// draft labels during a merge is not reclassified as a draft; explicitly
// unsent rows (is_sent = FALSE) remain drafts regardless.
func dedupDraftSQL(dialect Dialect, m, src string) string {
	deletedDraft := `(` + m + `.draft_authored AND ` + m + `.deleted_from_source_at IS NOT NULL
		AND ` + src + `.source_type <> 'msmail' AND ` + imapContentOriginSQL(dialect, m) + ` <> 'outgoing')`
	draftOrigin := imapContentOriginSQL(dialect, m) + ` = 'drafts'`
	draftLabel := `EXISTS (
		SELECT 1 FROM message_labels ml_draft
		JOIN labels l_draft ON l_draft.id = ml_draft.label_id
		WHERE ml_draft.message_id = ` + m + `.id
		  AND ` + dedupDraftLabelConditionSQL("l_draft") + `
	)`
	sentOverride := `(` + SentConfirmedSQL(dialect, "", m, src) + `
		OR EXISTS (
			SELECT 1 FROM message_labels ml_sent
			JOIN labels l ON l.id = ml_sent.label_id
			WHERE ml_sent.message_id = ` + m + `.id
			  AND ` + dedupSentLabelConditionSQL + `
		)
	)`
	return `CASE WHEN (
		NOT COALESCE(` + m + `.is_sent, TRUE)
		OR ((` + deletedDraft + ` OR ` + draftOrigin + ` OR ` + draftEvidenceInSchemaSQL("", m, src) + ` OR ` + draftLabel + `)
			AND NOT ` + sentOverride + `)
	) THEN 1 ELSE 0 END AS is_draft`
}

// duplicateGroupMessageColumns builds the SELECT column list shared by
// GetDuplicateGroupMessages and GetDuplicateGroupMessagesBatch: the message
// metadata, correlated subqueries (label count and from address), and EXISTS
// checks for Sent/Draft status and the source-merge archive-only marker.
// Both methods build their SELECT clause from this helper so the two queries
// can't drift apart; GetDuplicateGroupMessagesBatch prepends
// m.rfc822_message_id (needed to key its result map) since it has no per-call
// rfc822ID to bind.
func (s *Store) duplicateGroupMessageColumns() string {
	return `m.id, m.conversation_id, m.source_id, s.source_type, s.identifier,
		       m.source_message_id,
		       COALESCE(m.subject, ''), m.sent_at, m.archived_at,
		       COALESCE(m.rfc822_message_id, ''), COALESCE(CAST(m.metadata AS TEXT), ''),
		       CASE WHEN m.reply_to_message_id IS NOT NULL THEN 1 ELSE 0 END AS has_reply_parent,
		       CASE WHEN s.source_type IN ('gmail', 'google-groups') THEN
		           COALESCE((SELECT c.source_conversation_id FROM conversations c
		               WHERE c.id = m.conversation_id AND c.source_id = m.source_id), '')
		           ELSE '' END AS provider_thread_key,
		       (CASE WHEN mr.message_id IS NOT NULL THEN 1 ELSE 0 END) AS has_raw,
		       COALESCE(m.size_estimate, 0) AS payload_bytes,
		       COALESCE(m.attachment_count, 0) AS attachment_count,
		       CASE WHEN COALESCE(m.has_attachments, FALSE) THEN 1 ELSE 0 END AS has_attachments,
		       (SELECT COUNT(*) FROM message_labels ml
		          WHERE ml.message_id = m.id) AS label_count,
		       CASE WHEN COALESCE(m.is_from_me, FALSE) THEN 1 ELSE 0 END AS is_from_me,
		       ` + dedupHasSentSQL(s.dialect, "m") + `,
		       ` + dedupDraftSQL(s.dialect, "m", "s") + `,
		       COALESCE((
		           SELECT ` + identityindex.SenderAddressExpr("mr_from", "p_from") + `
		           FROM message_recipients mr_from
		           JOIN participants p_from
		             ON p_from.id = mr_from.participant_id
		           WHERE mr_from.message_id = m.id
		             AND mr_from.recipient_type = 'from'
		           LIMIT 1
		       ), '') AS from_email,
	       CASE WHEN EXISTS (
	           SELECT 1 FROM source_merge_archive_only_messages am
	           WHERE am.message_id = m.id
	       ) THEN 1 ELSE 0 END AS archive_only`
}

// GetDuplicateGroupMessages fetches every message row for a single RFC822
// duplicate group in one query. It is retained as the reference
// implementation that the equivalence test in dedup_test.go checks
// GetDuplicateGroupMessagesBatch against, and it is still exercised by its
// own pre-existing direct tests, even though Engine.Scan now calls
// GetDuplicateGroupMessagesBatch instead.
func (s *Store) GetDuplicateGroupMessages(
	rfc822ID string, sourceIDs ...int64,
) ([]DuplicateMessageRow, error) {
	storageForms := rfc822MessageIDStorageForms(rfc822ID)
	if len(storageForms) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(storageForms))
	args := make([]any, 0, len(storageForms)+len(sourceIDs))
	for i, form := range storageForms {
		placeholders[i] = "?"
		args = append(args, form)
	}
	query := `
		SELECT ` + s.duplicateGroupMessageColumns() + `
		FROM messages m
		JOIN sources s ON s.id = m.source_id
		LEFT JOIN message_raw mr ON mr.message_id = m.id
		WHERE m.rfc822_message_id IN (` + strings.Join(placeholders, ",") + `)
		  AND ` + LiveMessagesWhere("m", true)
	if len(sourceIDs) > 0 {
		placeholders = make([]string, len(sourceIDs))
		for i, id := range sourceIDs {
			placeholders[i] = "?"
			args = append(args, id)
		}
		query += " AND m.source_id IN (" + strings.Join(placeholders, ",") + ")"
	}
	query += " ORDER BY m.id"

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("get duplicate group messages: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var msgs []DuplicateMessageRow
	for rows.Next() {
		var dm DuplicateMessageRow
		var sentAt, archivedAt sql.NullTime
		var evidence duplicateMetadataEvidence
		var hasRaw, hasAttachments, isFromMe, hasSent, isDraft, archiveOnly int
		if err := rows.Scan(
			&dm.ID, &dm.ConversationID, &dm.SourceID, &dm.SourceType, &dm.SourceIdentifier,
			&dm.SourceMessageID, &dm.Subject, &sentAt, &archivedAt,
			&evidence.rfc822ID, &evidence.metadata, &evidence.hasReplyParent, &evidence.providerThreadKey,
			&hasRaw, &dm.PayloadBytes, &dm.AttachmentCount, &hasAttachments,
			&dm.LabelCount, &isFromMe, &hasSent, &isDraft,
			&dm.FromEmail, &archiveOnly,
		); err != nil {
			return nil, err
		}
		if sentAt.Valid {
			dm.SentAt = sentAt.Time
		}
		if archivedAt.Valid {
			dm.ArchivedAt = archivedAt.Time
		}
		dm.MetadataQuality = evidence.quality(dm.SourceType, dm.SourceMessageID)
		dm.HasRawMIME = hasRaw == 1
		dm.HasAttachments = hasAttachments == 1
		dm.IsFromMe = isFromMe == 1
		dm.HasSentLabel = hasSent == 1
		dm.IsDraft = isDraft == 1
		dm.ArchiveOnly = archiveOnly == 1
		msgs = append(msgs, dm)
	}
	return msgs, rows.Err()
}

// GetDuplicateGroupMessagesBatch is the batched form of
// GetDuplicateGroupMessages: it fetches every message row for many RFC822
// duplicate groups in a handful of chunked queries instead of one query per
// group (see kenn-io/msgvault#510 — 22,025 groups meant 22,025 unindexed
// queries). Returns a map keyed by RFC822 message ID; each value preserves
// the same per-group id-ascending order as GetDuplicateGroupMessages.
func (s *Store) GetDuplicateGroupMessagesBatch(
	rfc822IDs []string, sourceIDs ...int64,
) (map[string][]DuplicateMessageRow, error) {
	return s.GetDuplicateGroupMessagesBatchContext(
		context.Background(), rfc822IDs, sourceIDs...,
	)
}

// GetDuplicateGroupMessagesBatchContext is the request-aware form of
// GetDuplicateGroupMessagesBatch.
func (s *Store) GetDuplicateGroupMessagesBatchContext(
	ctx context.Context, rfc822IDs []string, sourceIDs ...int64,
) (map[string][]DuplicateMessageRow, error) {
	result := make(map[string][]DuplicateMessageRow)
	if len(rfc822IDs) == 0 {
		return result, nil
	}
	storageForms := make([]string, 0, 2*len(rfc822IDs))
	seenForms := make(map[string]struct{}, 2*len(rfc822IDs))
	groupByStorageForm := make(map[string]string, 2*len(rfc822IDs))
	for _, rfc822ID := range rfc822IDs {
		for _, form := range rfc822MessageIDStorageForms(rfc822ID) {
			if existingGroup, exists := groupByStorageForm[form]; exists && existingGroup != rfc822ID {
				return nil, fmt.Errorf(
					"%w: storage form %q maps to multiple duplicate groups %q and %q",
					ErrRFC822StorageFormCollision, form, existingGroup, rfc822ID,
				)
			}
			groupByStorageForm[form] = rfc822ID
			if _, exists := seenForms[form]; exists {
				continue
			}
			seenForms[form] = struct{}{}
			storageForms = append(storageForms, form)
		}
	}
	if len(storageForms) == 0 {
		return result, nil
	}

	// queryInChunksContext formats queryTemplate with fmt.Sprintf for its
	// single %s placeholder, so escape literal % (from LIKE patterns) in the
	// column list.
	selectCols := "\n\t\tm.rfc822_message_id, " + strings.ReplaceAll(s.duplicateGroupMessageColumns(), "%", "%%")

	// queryInChunks binds prefixArgs BEFORE the chunked %s placeholder, so
	// the source_id filter (prefixArgs) must appear textually before the
	// rfc822_message_id IN (%s) clause below — the reverse of
	// GetDuplicateGroupMessages's clause order, which binds rfc822ID first
	// via a plain "=" and has no ordering constraint to satisfy.
	var prefixArgs []any
	sourceFilter := ""
	if len(sourceIDs) > 0 {
		placeholders := make([]string, len(sourceIDs))
		for i, id := range sourceIDs {
			placeholders[i] = "?"
			prefixArgs = append(prefixArgs, id)
		}
		sourceFilter = "m.source_id IN (" + strings.Join(placeholders, ",") + ") AND "
	}

	queryTemplate := `
		SELECT` + selectCols + `
		FROM messages m
		JOIN sources s ON s.id = m.source_id
		LEFT JOIN message_raw mr ON mr.message_id = m.id
		WHERE ` + sourceFilter + `m.rfc822_message_id IN (%s)
		  AND ` + LiveMessagesWhere("m", true) + `
		ORDER BY m.id`

	err := queryInChunksContext(ctx, s.db, storageForms, prefixArgs, queryTemplate,
		func(rows *sqltrace.Rows) error {
			var dm DuplicateMessageRow
			var rfc822ID string
			var sentAt, archivedAt sql.NullTime
			var evidence duplicateMetadataEvidence
			var hasRaw, hasAttachments, isFromMe, hasSent, isDraft, archiveOnly int
			if err := rows.Scan(
				&rfc822ID, &dm.ID, &dm.ConversationID, &dm.SourceID, &dm.SourceType, &dm.SourceIdentifier,
				&dm.SourceMessageID, &dm.Subject, &sentAt, &archivedAt,
				&evidence.rfc822ID, &evidence.metadata, &evidence.hasReplyParent, &evidence.providerThreadKey,
				&hasRaw, &dm.PayloadBytes, &dm.AttachmentCount, &hasAttachments,
				&dm.LabelCount, &isFromMe, &hasSent, &isDraft,
				&dm.FromEmail, &archiveOnly,
			); err != nil {
				return err
			}
			if sentAt.Valid {
				dm.SentAt = sentAt.Time
			}
			if archivedAt.Valid {
				dm.ArchivedAt = archivedAt.Time
			}
			dm.MetadataQuality = evidence.quality(dm.SourceType, dm.SourceMessageID)
			dm.HasRawMIME = hasRaw == 1
			dm.HasAttachments = hasAttachments == 1
			dm.IsFromMe = isFromMe == 1
			dm.HasSentLabel = hasSent == 1
			dm.IsDraft = isDraft == 1
			dm.ArchiveOnly = archiveOnly == 1
			groupID, ok := groupByStorageForm[rfc822ID]
			if !ok {
				return fmt.Errorf("unexpected RFC822 Message-ID storage form %q", rfc822ID)
			}
			result[groupID] = append(result[groupID], dm)
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("get duplicate group messages batch: %w", err)
	}
	for groupID := range result {
		sort.Slice(result[groupID], func(i, j int) bool {
			return result[groupID][i].ID < result[groupID][j].ID
		})
	}
	return result, nil
}

func (s *Store) MergeDuplicates(
	ctx context.Context,
	survivorID int64, duplicateIDs []int64, batchID string,
) (*MergeResult, error) {
	if len(duplicateIDs) == 0 {
		return &MergeResult{}, nil
	}

	result := &MergeResult{}
	backfillRawSQL := s.dialect.InsertOrIgnore(`INSERT OR IGNORE INTO message_raw
			  (message_id, raw_data, raw_format, compression)
			SELECT ?, raw_data, raw_format, compression
			FROM message_raw WHERE message_id = ?`)
	softDeleteSQL := fmt.Sprintf(`UPDATE messages
			SET deleted_at = %s, delete_batch_id = ?
			WHERE id = ?`, s.dialect.Now())

	lock := attributionLock{}
	for _, id := range append([]int64{survivorID}, duplicateIDs...) {
		sourceID, err := s.messageSourceIDContext(ctx, id)
		if err != nil {
			return nil, err
		}
		if sourceID != 0 {
			lock.Sources = append(lock.Sources, sourceID)
		}
	}
	err := s.withAttributionTxContext(ctx, lock, func(tx *loggedTx) error {
		preserved, err := duplicateMergePreservesHistory(ctx, tx, survivorID, duplicateIDs)
		if err != nil {
			return err
		}
		if !preserved {
			return fmt.Errorf("duplicate merge into %d would hide historical content", survivorID)
		}
		var survivorIsDraft int
		if err := tx.QueryRowContext(
			ctx,
			`SELECT `+dedupDraftSQL(s.dialect, "m", "s")+`
			 FROM messages m
			 JOIN sources s ON s.id = m.source_id
			 WHERE m.id = ?`,
			survivorID,
		).Scan(&survivorIsDraft); err != nil {
			return fmt.Errorf("check survivor draft status: %w", err)
		}
		copyLabelsSQL := copyMergedLabelsSQL
		if survivorIsDraft == 0 {
			copyLabelsSQL = copyMergedNonDraftLabelsSQL
		}
		for _, dupID := range duplicateIDs {
			res, err := tx.ExecContext(ctx, copyLabelsSQL, survivorID, dupID)
			if err != nil {
				return fmt.Errorf("union labels from %d: %w", dupID, err)
			}
			affected, _ := res.RowsAffected()
			result.LabelsTransferred += int(affected)
		}

		var survivorHasRaw int
		if err := tx.QueryRowContext(
			ctx,
			`SELECT COUNT(*) FROM message_raw WHERE message_id = ?`,
			survivorID,
		).Scan(&survivorHasRaw); err != nil {
			return fmt.Errorf("check survivor raw MIME: %w", err)
		}
		if survivorHasRaw == 0 {
			for _, dupID := range duplicateIDs {
				res, err := tx.ExecContext(ctx, backfillRawSQL, survivorID, dupID)
				if err != nil {
					return fmt.Errorf("backfill raw MIME from %d: %w", dupID, err)
				}
				affected, _ := res.RowsAffected()
				if affected > 0 {
					result.RawMIMEBackfilled += int(affected)
					break
				}
			}
		}

		var hidden int64
		for _, dupID := range duplicateIDs {
			if _, err := tx.ExecContext(ctx, `UPDATE messages SET reply_to_message_id = ?
				WHERE reply_to_message_id = ?`, survivorID, dupID); err != nil {
				return fmt.Errorf("repoint replies from duplicate %d: %w", dupID, err)
			}
			res, err := tx.ExecContext(ctx, softDeleteSQL, batchID, dupID)
			if err != nil {
				return fmt.Errorf("soft-delete duplicate %d: %w", dupID, err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return fmt.Errorf("count hidden duplicates: %w", err)
			}
			hidden += n
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO message_raw_history (message_id, raw_data, raw_format, compression, replaced_at)
				SELECT ?, d.raw_data, d.raw_format, d.compression, d.replaced_at
				FROM message_raw_history d
				WHERE d.message_id = ? AND NOT EXISTS (
					SELECT 1 FROM message_raw_history s
					WHERE s.message_id = ? AND s.replaced_at = d.replaced_at
					  AND s.raw_format = d.raw_format AND s.raw_data = d.raw_data
					  AND s.compression IS NOT DISTINCT FROM d.compression
				)
				ORDER BY d.id`, survivorID, dupID, survivorID); err != nil {
				return fmt.Errorf("copy raw history from %d: %w", dupID, err)
			}
		}
		if err := s.journalDedupChange(ctx, tx, hidden); err != nil {
			return err
		}
		for _, dupID := range duplicateIDs {
			if err := s.copyLoopDecisionTx(ctx, tx, dupID, survivorID); err != nil {
				return err
			}
			if err := recordMeetingCopyTx(ctx, tx, dupID, survivorID); err != nil {
				return err
			}
		}
		if result.RawMIMEBackfilled > 0 {
			if _, err := s.refreshEmailLinkageTx(ctx, tx, survivorID, emailLinkageInput{}); err != nil {
				return err
			}
			_, err := s.refreshAccountAttributionTx(ctx, tx, survivorID, deliveryInput{reloadMIME: true})
			return err
		}
		return s.refreshAccountAttributionIfOutboundChangedTx(ctx, tx, survivorID, func() error { return nil })
	})
	return result, err
}

func (s *Store) GetAllRawMIMECandidates(
	ctx context.Context,
	sourceIDs ...int64,
) ([]ContentHashCandidate, error) {
	query := `
		SELECT m.id, m.source_id, s.source_type, s.identifier,
		       m.source_message_id,
		       COALESCE(m.subject, ''), m.sent_at, m.archived_at,
		       COALESCE(m.rfc822_message_id, ''), COALESCE(CAST(m.metadata AS TEXT), ''),
		       CASE WHEN m.reply_to_message_id IS NOT NULL THEN 1 ELSE 0 END AS has_reply_parent,
		       CASE WHEN s.source_type IN ('gmail', 'google-groups') THEN
		           COALESCE((SELECT c.source_conversation_id FROM conversations c
		               WHERE c.id = m.conversation_id AND c.source_id = m.source_id), '')
		           ELSE '' END AS provider_thread_key,
		       COALESCE(m.size_estimate, 0) AS payload_bytes,
		       COALESCE(m.attachment_count, 0) AS attachment_count,
		       CASE WHEN COALESCE(m.has_attachments, FALSE) THEN 1 ELSE 0 END AS has_attachments,
		       (SELECT COUNT(*) FROM message_labels ml
		          WHERE ml.message_id = m.id) AS label_count,
		       CASE WHEN COALESCE(m.is_from_me, FALSE) THEN 1 ELSE 0 END AS is_from_me,
		       ` + dedupHasSentSQL(s.dialect, "m") + `,
		       ` + dedupDraftSQL(s.dialect, "m", "s") + `,
		       COALESCE((
		           SELECT ` + identityindex.SenderAddressExpr("mr_from", "p_from") + `
		           FROM message_recipients mr_from
		           JOIN participants p_from
		             ON p_from.id = mr_from.participant_id
		           WHERE mr_from.message_id = m.id
		             AND mr_from.recipient_type = 'from'
		           LIMIT 1
		       ), '') AS from_email,
		       CASE WHEN EXISTS (
		           SELECT 1 FROM source_merge_archive_only_messages am
		           WHERE am.message_id = m.id
		       ) THEN 1 ELSE 0 END AS archive_only
		FROM messages m
		JOIN sources s ON s.id = m.source_id
		JOIN message_raw mr ON mr.message_id = m.id
		WHERE ` + LiveMessagesWhere("m", true) + ` AND mr.raw_format = 'mime'`
	var args []any
	if len(sourceIDs) > 0 {
		placeholders := make([]string, len(sourceIDs))
		for i, id := range sourceIDs {
			placeholders[i] = "?"
			args = append(args, id)
		}
		query += " AND m.source_id IN (" + strings.Join(placeholders, ",") + ")"
	}
	query += " ORDER BY m.id"

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get all raw MIME candidates: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var candidates []ContentHashCandidate
	for rows.Next() {
		var c ContentHashCandidate
		var sentAt, archivedAt sql.NullTime
		var evidence duplicateMetadataEvidence
		var hasAttachments, isFromMe, hasSent, isDraft, archiveOnly int
		if err := rows.Scan(
			&c.ID, &c.SourceID, &c.SourceType, &c.SourceIdentifier,
			&c.SourceMessageID, &c.Subject, &sentAt, &archivedAt,
			&evidence.rfc822ID, &evidence.metadata, &evidence.hasReplyParent, &evidence.providerThreadKey,
			&c.PayloadBytes, &c.AttachmentCount, &hasAttachments,
			&c.LabelCount, &isFromMe, &hasSent, &isDraft, &c.FromEmail, &archiveOnly,
		); err != nil {
			return nil, err
		}
		if sentAt.Valid {
			c.SentAt = sentAt.Time
		}
		if archivedAt.Valid {
			c.ArchivedAt = archivedAt.Time
		}
		c.MetadataQuality = evidence.quality(c.SourceType, c.SourceMessageID)
		c.HasAttachments = hasAttachments == 1
		c.IsFromMe = isFromMe == 1
		c.HasSentLabel = hasSent == 1
		c.IsDraft = isDraft == 1
		c.ArchiveOnly = archiveOnly == 1
		candidates = append(candidates, c)
	}
	return candidates, rows.Err()
}

func (s *Store) StreamMessageRaw(
	messageIDs []int64,
	fn func(messageID int64, rawData []byte, compression string),
) error {
	return s.StreamMessageRawContext(context.Background(), messageIDs, fn)
}

func (s *Store) StreamMessageRawContext(ctx context.Context, messageIDs []int64, fn func(messageID int64, rawData []byte, compression string)) error {
	const chunkSize = 500
	for start := 0; start < len(messageIDs); start += chunkSize {
		end := min(start+chunkSize, len(messageIDs))
		chunk := messageIDs[start:end]

		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			placeholders[i] = "?"
			args[i] = id
		}

		query := "SELECT message_id, raw_data, compression FROM message_raw WHERE message_id IN (" +
			strings.Join(placeholders, ",") + ")"
		rows, err := s.db.QueryContext(ctx, s.Rebind(query), args...)
		if err != nil {
			return fmt.Errorf("stream message raw: %w", err)
		}

		for rows.Next() {
			var msgID int64
			var rawData []byte
			var compression sql.NullString
			if err := rows.Scan(&msgID, &rawData, &compression); err != nil {
				_ = rows.Close()
				return err
			}
			comp := ""
			if compression.Valid {
				comp = compression.String
			}
			fn(msgID, rawData, comp)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
	}
	return nil
}

// UndoDedup restores soft-deleted duplicates from a dedup batch by
// clearing deleted_at and delete_batch_id. Merge side effects (labels
// copied to survivors, raw MIME backfilled onto survivors) are not
// reversed — those changes are additive enrichment that leaves
// survivors strictly better off.
func (s *Store) UndoDedup(ctx context.Context, batchID string) (int64, error) {
	var count int64
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		result, err := tx.ExecContext(ctx, `UPDATE messages SET deleted_at=NULL WHERE delete_batch_id=?`, batchID)
		if err != nil {
			return err
		}
		count, err = result.RowsAffected()
		if err != nil {
			return err
		}
		if count == 0 {
			return nil
		}
		if err := s.recomputeConversationStatsWith(boundQuerier{ctx: ctx, q: tx}, "id IN (SELECT conversation_id FROM messages WHERE delete_batch_id = ?)", batchID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET delete_batch_id=NULL WHERE delete_batch_id=?`, batchID); err != nil {
			return err
		}
		return s.journalDedupChange(ctx, tx, count)
	})
	if err != nil {
		return 0, fmt.Errorf("undo dedup: %w", err)
	}
	return count, nil
}

// DeleteDedupedBatch permanently deletes all hidden rows associated with a
// dedup batch. Only deletes rows where deleted_at IS NOT NULL AND
// delete_batch_id = batchID. Returns the number of rows deleted.
//
// This is irreversible. Caller is responsible for backups.
// Attachments cascade-delete from the metadata row; on-disk blobs are
// content-addressed and survive until separate cleanup.
func (s *Store) DeleteDedupedBatch(batchID string) (int64, error) {
	return s.DeleteDedupedBatchContext(context.Background(), batchID)
}

// DeleteDedupedBatchContext is the request-aware form of DeleteDedupedBatch.
func (s *Store) DeleteDedupedBatchContext(
	ctx context.Context,
	batchID string,
) (int64, error) {
	return s.DeleteDedupedBatchesContext(ctx, []string{batchID})
}

// DeleteDedupedBatches permanently deletes all hidden rows associated with
// the selected dedup batches in one transaction.
func (s *Store) DeleteDedupedBatches(batchIDs []string) (int64, error) {
	return s.DeleteDedupedBatchesContext(context.Background(), batchIDs)
}

// DeleteDedupedBatchesContext is the request-aware form of
// DeleteDedupedBatches. The selected batches commit or roll back as one unit,
// so cancellation cannot leave only a prefix deleted.
func (s *Store) DeleteDedupedBatchesContext(
	ctx context.Context,
	batchIDs []string,
) (int64, error) {
	if len(batchIDs) == 0 {
		return 0, nil
	}

	// runMaintenance disables the pool-wide 30s statement_timeout for this
	// tx: the cascade DELETE is unbounded and exceeds 30s on a large archive
	// (finding S1). No-op timeout reset on SQLite.
	var deleted int64
	err := s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
		if err := s.fenceMessageDeleteTx(ctx, tx); err != nil {
			return err
		}
		for _, batchID := range batchIDs {
			if err := s.preservePurgedMeetingDecisions(ctx, tx, `delete_batch_id = ? AND deleted_at IS NOT NULL`, batchID); err != nil {
				return err
			}
			result, err := tx.ExecContext(ctx, `
				DELETE FROM messages
				WHERE delete_batch_id = ? AND deleted_at IS NOT NULL
			`, batchID)
			if err != nil {
				return fmt.Errorf("delete dedup batch %q: %w", batchID, err)
			}
			affected, err := result.RowsAffected()
			if err != nil {
				return fmt.Errorf("count deleted dedup batch %q: %w", batchID, err)
			}
			deleted += affected
		}
		return s.eraseDeletedMessageEvidence(ctx, tx.callerTransaction())
	})
	if err != nil {
		return 0, err
	}
	return deleted, nil
}

func (s *Store) CountDedupedBatches(batchIDs []string) ([]DedupedBatchCount, int64, error) {
	return s.CountDedupedBatchesContext(context.Background(), batchIDs)
}

// CountDedupedBatchesContext is the request-aware form of
// CountDedupedBatches.
func (s *Store) CountDedupedBatchesContext(
	ctx context.Context,
	batchIDs []string,
) ([]DedupedBatchCount, int64, error) {
	stats := make([]DedupedBatchCount, 0, len(batchIDs))
	var total int64
	for _, id := range batchIDs {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		var count int64
		err := s.db.QueryRowContext(ctx,
			s.Rebind("SELECT COUNT(*) FROM messages WHERE delete_batch_id = ? AND deleted_at IS NOT NULL"),
			id,
		).Scan(&count)
		if err != nil {
			return nil, 0, fmt.Errorf("count rows for batch %q: %w", id, err)
		}
		total += count
		stats = append(stats, DedupedBatchCount{ID: id, Count: count})
	}
	return stats, total, nil
}

func (s *Store) CountAllDeduped() (total int64, distinctBatches int64, err error) {
	return s.CountAllDedupedContext(context.Background())
}

// CountAllDedupedContext is the request-aware form of CountAllDeduped.
func (s *Store) CountAllDedupedContext(
	ctx context.Context,
) (total int64, distinctBatches int64, err error) {
	if err := s.db.QueryRowContext(ctx,
		s.Rebind("SELECT COUNT(*) FROM messages WHERE deleted_at IS NOT NULL AND delete_batch_id IS NOT NULL"),
	).Scan(&total); err != nil {
		return 0, 0, fmt.Errorf("count hidden messages: %w", err)
	}
	if err := s.db.QueryRowContext(ctx,
		s.Rebind("SELECT COUNT(DISTINCT delete_batch_id) FROM messages WHERE deleted_at IS NOT NULL AND delete_batch_id IS NOT NULL"),
	).Scan(&distinctBatches); err != nil {
		return 0, 0, fmt.Errorf("count distinct batches: %w", err)
	}
	return total, distinctBatches, nil
}

// DeleteAllDeduped permanently deletes every dedup-hidden row regardless of
// batch. Returns the number of rows deleted and the number of distinct
// batches affected.
//
// The delete is gated on the positive marker `delete_batch_id IS NOT NULL`
// in addition to `deleted_at IS NOT NULL` so that the contract is "permanently
// remove rows the dedup pipeline soft-hid." If a future feature ever adds
// another soft-delete semantics that writes deleted_at without a batch ID
// (e.g. a "trash" view, a per-message user hide), this command will leave
// those rows alone — they are not dedup-hidden and have no business being
// purged by the local dedup hard-delete rung.
//
// This is irreversible. Caller is responsible for backups.
// Attachments cascade-delete from the metadata row; on-disk blobs are
// content-addressed and survive until separate cleanup.
func (s *Store) DeleteAllDeduped() (deleted int64, distinctBatches int64, err error) {
	return s.DeleteAllDedupedContext(context.Background())
}

// DeleteAllDedupedContext is the request-aware form of DeleteAllDeduped.
func (s *Store) DeleteAllDedupedContext(
	ctx context.Context,
) (deleted int64, distinctBatches int64, err error) {
	// runMaintenance wraps the count + cascade DELETE in one transaction with
	// the pool-wide 30s statement_timeout disabled: the unbounded cascade
	// DELETE exceeds 30s on a large archive (finding S1). The count and the
	// delete share the tx so they observe the same snapshot, as before.
	// No-op timeout reset on SQLite.
	err = s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
		if err := s.fenceMessageDeleteTx(ctx, tx); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(DISTINCT delete_batch_id)
			FROM messages
			WHERE deleted_at IS NOT NULL AND delete_batch_id IS NOT NULL
		`).Scan(&distinctBatches); err != nil {
			return fmt.Errorf("delete all dedup-hidden: count batches: %w", err)
		}
		if err := s.preservePurgedMeetingDecisions(ctx, tx, `deleted_at IS NOT NULL AND delete_batch_id IS NOT NULL`); err != nil {
			return err
		}

		result, err := tx.ExecContext(ctx, `
			DELETE FROM messages
			WHERE deleted_at IS NOT NULL AND delete_batch_id IS NOT NULL
		`)
		if err != nil {
			return fmt.Errorf("delete all dedup-hidden: delete: %w", err)
		}
		deleted, err = result.RowsAffected()
		if err != nil {
			return fmt.Errorf("delete all dedup-hidden: rows affected: %w", err)
		}
		return s.eraseDeletedMessageEvidence(ctx, tx.callerTransaction())
	})
	if err != nil {
		return 0, 0, err
	}
	return deleted, distinctBatches, nil
}

func (s *Store) CountActiveMessages(sourceIDs ...int64) (int64, error) {
	return s.CountActiveMessagesContext(context.Background(), sourceIDs...)
}

// CountActiveMessagesContext is the request-aware form of
// CountActiveMessages.
func (s *Store) CountActiveMessagesContext(ctx context.Context, sourceIDs ...int64) (int64, error) {
	query := "SELECT COUNT(*) FROM messages WHERE " + LiveMessagesWhere("", true)
	var args []any
	if len(sourceIDs) > 0 {
		placeholders := make([]string, len(sourceIDs))
		for i, id := range sourceIDs {
			placeholders[i] = "?"
			args = append(args, id)
		}
		query += " AND source_id IN (" + strings.Join(placeholders, ",") + ")"
	}
	scope, scopeArgs := s.incomingScopeClause(ctx, "messages.id", "messages.source_id")
	query += scope
	args = append(args, scopeArgs...)
	var count int64
	err := s.db.QueryRowContext(ctx, query, args...).Scan(&count)
	return count, err
}

// CountSourceDeletedMessages returns the count of archived messages that were
// deleted from their source account (retained in the archive). It is the exact
// complement of CountActiveMessages within the non-dedup-hidden population, so
// active + source-deleted is the canonical archived total.
func (s *Store) CountSourceDeletedMessages(sourceIDs ...int64) (int64, error) {
	return s.CountSourceDeletedMessagesContext(context.Background(), sourceIDs...)
}

// CountSourceDeletedMessagesContext is the request-aware form of
// CountSourceDeletedMessages.
func (s *Store) CountSourceDeletedMessagesContext(
	ctx context.Context,
	sourceIDs ...int64,
) (int64, error) {
	query := "SELECT COUNT(*) FROM messages WHERE " + SourceDeletedMessagesWhere("")
	var args []any
	if len(sourceIDs) > 0 {
		placeholders := make([]string, len(sourceIDs))
		for i, id := range sourceIDs {
			placeholders[i] = "?"
			args = append(args, id)
		}
		query += " AND source_id IN (" + strings.Join(placeholders, ",") + ")"
	}
	scope, scopeArgs := s.incomingScopeClause(ctx, "messages.id", "messages.source_id")
	query += scope
	args = append(args, scopeArgs...)
	var count int64
	err := s.db.QueryRowContext(ctx, query, args...).Scan(&count)
	return count, err
}

const rfc822IDBackfillBatchSize = 1000

func (s *Store) rfc822IDBackfillBatch() int {
	if s.rfc822IDBackfillBatchSizeOverride > 0 {
		return s.rfc822IDBackfillBatchSizeOverride
	}
	return rfc822IDBackfillBatchSize
}

type rfc822IDBackfillBatch struct {
	items      []rfc822IDBackfillItem
	candidates int64
	failed     int64
	lastID     int64
}

func (s *Store) rfc822IDBackfillBatchQuery(
	sourceIDs []int64, lastID int64, lockRows bool,
) (string, []any) {
	scopeClause, scopeArgs := rfc822IDBackfillSourceScope(sourceIDs)
	query := `SELECT m.id, m.source_id, mr.raw_data, mr.raw_format, mr.compression
		FROM messages m
		JOIN message_raw mr ON mr.message_id = m.id
		WHERE (m.rfc822_message_id IS NULL OR m.rfc822_message_id = '')
		  AND mr.raw_format = 'mime'
		  AND ` + LiveMessagesWhere("m", true) + `
		  AND m.id > ?` + scopeClause + `
		ORDER BY m.id
		LIMIT ?`
	if lockRows {
		query += s.dialect.SelectForUpdate()
	}
	args := append([]any{lastID}, scopeArgs...)
	args = append(args, s.rfc822IDBackfillBatch())
	return s.dialect.Rebind(query), args
}

// readRFC822IDBackfillBatch derives at most one bounded plan or apply page and
// closes its rows before returning. rawData is retained only for the row
// currently being parsed; the returned slice contains compact derivation
// metadata, never MIME payloads.
func readRFC822IDBackfillBatch(
	rows rowsScanner, rejectNULMessageID bool,
) (rfc822IDBackfillBatch, error) {
	batch := rfc822IDBackfillBatch{}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			item        rfc822IDBackfillItem
			rawData     []byte
			rawFormat   string
			compression sql.NullString
		)
		if err := rows.Scan(
			&item.MessageID, &item.SourceID, &rawData, &rawFormat, &compression,
		); err != nil {
			return rfc822IDBackfillBatch{}, fmt.Errorf("scan RFC822 ID backfill candidate: %w", err)
		}
		batch.candidates++
		batch.lastID = item.MessageID
		item.RawInputSHA256 = rfc822IDBackfillRawFingerprint(rawData, rawFormat, compression)
		var ok bool
		item.RFC822MessageID, ok = deriveRFC822MessageID(rawData, compression)
		if !ok || (rejectNULMessageID && strings.IndexByte(item.RFC822MessageID, 0) >= 0) {
			batch.failed++
			continue
		}
		batch.items = append(batch.items, item)
	}
	if err := rows.Err(); err != nil {
		return rfc822IDBackfillBatch{}, fmt.Errorf("iterate RFC822 ID backfill candidates: %w", err)
	}
	if err := rows.Close(); err != nil {
		return rfc822IDBackfillBatch{}, fmt.Errorf("close RFC822 ID backfill candidates: %w", err)
	}
	return batch, nil
}

func (s *Store) PlanRFC822IDBackfill(
	ctx context.Context, sourceIDs []int64,
) (RFC822IDBackfillPlan, error) {
	lastID := int64(0)
	plan := RFC822IDBackfillPlan{}
	digest := newRFC822IDBackfillDigest()

	for {
		query, args := s.rfc822IDBackfillBatchQuery(sourceIDs, lastID, false)
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return RFC822IDBackfillPlan{}, fmt.Errorf("fetch RFC822 ID backfill batch: %w", err)
		}
		batch, err := readRFC822IDBackfillBatch(rows, s.IsPostgreSQL())
		if err != nil {
			return RFC822IDBackfillPlan{}, err
		}
		plan.Candidates += batch.candidates
		plan.Failed += batch.failed
		for _, item := range batch.items {
			digest.Add(item)
			plan.Ready++
		}
		if batch.candidates == 0 {
			break
		}
		lastID = batch.lastID
	}

	plan.digest = digest.Sum()
	return plan, nil
}

func rfc822IDBackfillSourceScope(sourceIDs []int64) (string, []any) {
	if len(sourceIDs) == 0 {
		return "", nil
	}
	placeholders := make([]string, len(sourceIDs))
	args := make([]any, len(sourceIDs))
	for i, sourceID := range sourceIDs {
		placeholders[i] = "?"
		args[i] = sourceID
	}
	return " AND m.source_id IN (" + strings.Join(placeholders, ",") + ")", args
}

func (s *Store) ApplyRFC822IDBackfill(
	ctx context.Context,
	sourceIDs []int64,
	plan RFC822IDBackfillPlan,
	progress func(done, total int64),
) (updated int64, retErr error) {
	if plan.Ready == 0 {
		return 0, nil
	}
	if err := validateRFC822IDBackfillPlan(plan); err != nil {
		return 0, err
	}

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return 0, fmt.Errorf("acquire RFC822 ID backfill connection: %w", err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, s.dialect.BeginWriteSQL()); err != nil {
		return 0, fmt.Errorf("begin RFC822 ID backfill transaction: %w", err)
	}
	committed := false
	defer func() {
		retErr = finishRFC822IDBackfillTransaction(ctx, conn, committed, retErr)
	}()

	applied, digest, err := s.applyRFC822IDBackfillRows(ctx, conn, sourceIDs)
	if err != nil {
		return 0, err
	}
	if err := validateAppliedRFC822IDBackfill(plan, digest); err != nil {
		return 0, err
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return 0, fmt.Errorf("commit RFC822 ID backfill transaction: %w", err)
	}
	committed = true
	updated = applied
	reportRFC822IDBackfillProgress(progress, plan.Candidates)
	return updated, nil
}

func finishRFC822IDBackfillTransaction(
	ctx context.Context, conn *sql.Conn, committed bool, retErr error,
) error {
	if committed {
		return retErr
	}
	rollbackCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx), manualTransactionCleanupTimeout)
	defer cancel()
	if _, err := conn.ExecContext(rollbackCtx, "ROLLBACK"); err != nil && retErr == nil {
		return fmt.Errorf("rollback RFC822 ID backfill transaction: %w", err)
	}
	return retErr
}

func reportRFC822IDBackfillProgress(progress func(done, total int64), candidates int64) {
	if progress != nil {
		progress(candidates, candidates)
	}
}

func validateRFC822IDBackfillPlan(plan RFC822IDBackfillPlan) error {
	if plan.Ready < 0 || plan.Ready > plan.Candidates || plan.Digest() == "" {
		return errors.New("invalid RFC822 ID backfill plan")
	}
	return nil
}

func (s *Store) applyRFC822IDBackfillRows(
	ctx context.Context, conn *sql.Conn, sourceIDs []int64,
) (int64, *rfc822IDBackfillDigest, error) {
	applied := int64(0)
	lastID := int64(0)
	digest := newRFC822IDBackfillDigest()
	for {
		query, args := s.rfc822IDBackfillBatchQuery(sourceIDs, lastID, true)
		//nolint:rowserrcheck // The bounded-page reader owns rows and checks Err.
		rows, err := conn.QueryContext(ctx, query, args...)
		if err != nil {
			return 0, digest, fmt.Errorf("fetch RFC822 ID backfill apply batch: %w", err)
		}
		batch, err := readRFC822IDBackfillBatch(rows, s.IsPostgreSQL())
		if err != nil {
			return 0, digest, err
		}
		batchApplied, err := s.applyRFC822IDBackfillBatch(ctx, conn, batch, digest)
		if err != nil {
			return 0, digest, err
		}
		applied += batchApplied
		if batch.candidates == 0 {
			return applied, digest, nil
		}
		lastID = batch.lastID
	}
}

func (s *Store) applyRFC822IDBackfillBatch(
	ctx context.Context,
	conn *sql.Conn,
	batch rfc822IDBackfillBatch,
	digest *rfc822IDBackfillDigest,
) (int64, error) {
	for _, item := range batch.items {
		digest.Add(item)
		if err := s.updateRFC822IDBackfillItem(ctx, conn, item); err != nil {
			return 0, err
		}
	}
	return int64(len(batch.items)), nil
}

func (s *Store) updateRFC822IDBackfillItem(
	ctx context.Context, conn *sql.Conn, item rfc822IDBackfillItem,
) error {
	result, err := conn.ExecContext(ctx, s.dialect.Rebind(
		`UPDATE messages SET rfc822_message_id = ?
		 WHERE id = ? AND source_id = ?
		   AND (rfc822_message_id IS NULL OR rfc822_message_id = '')
		   AND `+LiveMessagesWhere("", true)),
		item.RFC822MessageID, item.MessageID, item.SourceID)
	if err != nil {
		return fmt.Errorf("update RFC822 ID backfill message %d: %w", item.MessageID, err)
	}
	matched, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected for RFC822 ID backfill message %d: %w", item.MessageID, err)
	}
	if matched != 1 {
		return fmt.Errorf(
			"%w: message %d no longer matches the confirmed candidate",
			ErrRFC822IDBackfillPlanChanged, item.MessageID,
		)
	}
	return nil
}

func validateAppliedRFC822IDBackfill(
	plan RFC822IDBackfillPlan, digest *rfc822IDBackfillDigest,
) error {
	if digest.count == plan.Ready && digest.Sum() == plan.Digest() {
		return nil
	}
	return fmt.Errorf(
		"%w: confirmed %d derivations but found %d",
		ErrRFC822IDBackfillPlanChanged, plan.Ready, digest.count,
	)
}

func deriveRFC822MessageID(rawData []byte, compression sql.NullString) (string, bool) {
	raw, err := rawmessage.Decode(rawData, compression)
	if err != nil {
		return "", false
	}
	parsed, err := mime.Parse(raw)
	if err != nil {
		return "", false
	}
	normalizedID := mime.StorableMessageID(mime.NormalizeMessageID(parsed.MessageID))
	return normalizedID, normalizedID != ""
}

func (s *Store) hiddenDuplicateBatches(ctx context.Context, q accountIdentityQuerier, sourceID int64) ([]string, error) {
	canonical := s.dialect.RFC822CanonicalIDExpr
	key := canonical("h.rfc822_message_id")
	query := `SELECT h.id, h.delete_batch_id, EXISTS (SELECT 1 FROM messages m WHERE m.source_id = ?
			AND h.rfc822_message_id <> '' AND ` + canonical("m.rfc822_message_id") + ` = ` + key + `
			AND ` + LiveMessagesWhere("m", false) + `)
		FROM messages h
		WHERE h.source_id <> ? AND h.deleted_at IS NOT NULL AND h.delete_batch_id IS NOT NULL`
	rows, err := q.QueryContext(ctx, s.Rebind(query), sourceID, sourceID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var batches []string
	var unmatched []int64
	for rows.Next() {
		var id int64
		var batch string
		var matched bool
		if err := rows.Scan(&id, &batch, &matched); err != nil {
			return nil, err
		}
		if matched {
			batches = append(batches, batch)
		} else {
			unmatched = append(unmatched, id)
		}
	}
	if err := rows.Err(); err != nil || len(unmatched) == 0 {
		return batches, err
	}

	// Content deduplication can match mail with missing or different IDs. Meeting
	// records stay out: undoing before removal would drop their link choices.
	removed, err := s.visibleMessageHashes(ctx, q, sourceID)
	if err != nil || len(removed) == 0 {
		return batches, err
	}
	query = `SELECT m.delete_batch_id, r.raw_data, r.compression
		FROM messages m JOIN message_raw r ON r.message_id = m.id
		WHERE COALESCE(r.raw_format, 'mime') = 'mime' AND m.id IN (%s)`
	err = queryInChunksContext(ctx, q, unmatched, nil, query, func(rows *sqltrace.Rows) error {
		var batch string
		var raw []byte
		var compression sql.NullString
		if err := rows.Scan(&batch, &raw, &compression); err != nil {
			return err
		}
		_, hash, err := mime.NormalizedRawMIMEHashes(raw, compression.String)
		if err == nil && removed[hash] {
			batches = append(batches, batch)
		}
		return nil
	})
	return batches, err
}

func (s *Store) visibleMessageHashes(ctx context.Context, q contextRowsQuerier, sourceID int64) (map[string]bool, error) {
	query := `SELECT r.raw_data, r.compression FROM messages m JOIN message_raw r ON r.message_id = m.id
		WHERE m.source_id = ? AND COALESCE(r.raw_format, 'mime') = 'mime' AND ` + LiveMessagesWhere("m", false)
	rows, err := q.QueryContext(ctx, s.Rebind(query), sourceID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	hashes := make(map[string]bool)
	for rows.Next() {
		var raw []byte
		var compression sql.NullString
		if err := rows.Scan(&raw, &compression); err != nil {
			return nil, err
		}
		_, hash, err := mime.NormalizedRawMIMEHashes(raw, compression.String)
		if err == nil {
			hashes[hash] = true
		}
	}
	return hashes, rows.Err()
}
