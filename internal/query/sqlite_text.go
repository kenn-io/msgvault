package query

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"hash"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/query/querydialect"
	"go.kenn.io/msgvault/internal/store"
)

// Compile-time interface assertion.
var _ TextEngine = (*SQLiteEngine)(nil)
var _ TextSnapshotter = (*SQLiteEngine)(nil)
var _ TextSnapshotReader = (*SQLiteEngine)(nil)

// TextSnapshotRevision tracks chat message changes, including body edits, and
// conversation titles. Conversation-list revisions hash the ordered metadata.
// Timelines filtered by search, label, contact name, or contact phone hash
// their full filtered result.
// Pagination is excluded from all revisions.
func (e *SQLiteEngine) TextSnapshotRevision(
	ctx context.Context, scope TextSnapshotScope,
) (string, error) {
	if scope.ConversationID != nil {
		_, revision, err := readSQLiteTimelineSnapshot(ctx, e, scope, false)
		return revision, err
	}
	_, revision, err := readSQLiteTextSnapshot(
		ctx, e, scope, 100, false, scanTextConversationSnapshotRow,
	)
	return revision, err
}

// ListConversationsSnapshot returns one conversation page and the revision of
// its complete logical result from the same ordered query.
func (e *SQLiteEngine) ListConversationsSnapshot(
	ctx context.Context, filter TextFilter,
) ([]ConversationRow, string, error) {
	return readSQLiteTextSnapshot(
		ctx, e, TextSnapshotScope{Filter: filter}, 100, true,
		scanTextConversationSnapshotRow,
	)
}

// ListConversationMessagesSnapshot returns one timeline page and a revision
// that tracks message and body edits and the conversation title
// from the same read transaction. Timelines filtered by search, label, contact
// name, or contact phone hash their full filtered result.
func (e *SQLiteEngine) ListConversationMessagesSnapshot(
	ctx context.Context, conversationID int64, filter TextFilter,
) ([]MessageSummary, string, error) {
	scope := TextSnapshotScope{ConversationID: &conversationID, Filter: filter}
	return readSQLiteTimelineSnapshot(ctx, e, scope, true)
}

const sqliteTimelineSnapshotProbe = `SELECT
	COUNT(*), MAX(content_changed_at),
	COALESCE(julianday(MAX(content_changed_at)) BETWEEN julianday('now', '-0.002 seconds') AND julianday('now'), 0) AS recent,
	COALESCE((SELECT updated_at FROM conversations WHERE id = ?), ''),
	COALESCE((SELECT title FROM conversations WHERE id = ?), ''),
	COALESCE((SELECT source_conversation_id FROM conversations WHERE id = ?), '')
FROM messages WHERE conversation_id = ?`

const postgresTimelineSnapshotProbe = `SELECT
	COUNT(*), CAST(MAX(content_changed_at) AS TEXT),
	COALESCE(MAX(content_changed_at) BETWEEN NOW() - INTERVAL '2 milliseconds' AND NOW(), FALSE) AS recent,
	COALESCE((SELECT CAST(updated_at AS TEXT) FROM conversations WHERE id = ?), ''),
	COALESCE((SELECT title FROM conversations WHERE id = ?), ''),
	COALESCE((SELECT source_conversation_id FROM conversations WHERE id = ?), '')
FROM messages WHERE conversation_id = ?`

func timelineSnapshotProbe(d querydialect.Dialect) string {
	if _, isPG := d.(querydialect.PostgreSQL); isPG {
		return postgresTimelineSnapshotProbe
	}
	return sqliteTimelineSnapshotProbe
}

func textTimeGranularityName(g TimeGranularity) string {
	switch g {
	case TimeYear:
		return "year"
	case TimeDay:
		return querydialect.TimeGranularityDay
	default:
		return querydialect.TimeGranularityMonth
	}
}

func textSourceLabelExpr(alias string) string {
	return "COALESCE(NULLIF(TRIM(" + alias + ".display_name), ''), NULLIF(" + alias + ".source_type, ''))"
}

func readSQLiteTimelineSnapshot(
	ctx context.Context, e *SQLiteEngine, scope TextSnapshotScope, collectPage bool,
) ([]MessageSummary, string, error) {
	if scope.Filter.SearchQuery != "" || scope.Filter.Label != "" || scope.Filter.ContactName != "" || scope.Filter.ContactPhone != "" {
		return readSQLiteTextSnapshot(ctx, e, scope, 500, collectPage, scanTextMessageSnapshotRow)
	}
	return withSQLiteTextSnapshot(ctx, e, scope, func(tx *sql.Tx, hasher hash.Hash) ([]MessageSummary, error) {
		conversationID := *scope.ConversationID
		var count int64
		var recent bool
		var changedAt sql.NullString
		var conversationUpdatedAt, conversationTitle, sourceConversationID string
		if err := tx.QueryRowContext(ctx, e.dialect.Rebind(timelineSnapshotProbe(e.dialect)), conversationID, conversationID, conversationID, conversationID).Scan(
			&count, &changedAt, &recent, &conversationUpdatedAt, &conversationTitle, &sourceConversationID,
		); err != nil {
			return nil, fmt.Errorf("probe text timeline snapshot: %w", err)
		}
		for _, field := range []any{conversationID, count, changedAt.String, conversationUpdatedAt, conversationTitle, sourceConversationID} {
			writeSnapshotField(hasher, snapshotFieldBytes(field))
		}
		if len(scope.Filter.ParticipantIDs) > 0 {
			condition, args := sqliteTextParticipantCondition("c.id", scope.Filter.ParticipantIDs)
			args = append([]any{conversationID}, args...)
			var matches bool
			query := `SELECT EXISTS(SELECT 1 FROM conversations c WHERE c.id = ? AND ` + condition + `)`
			if err := tx.QueryRowContext(ctx, e.dialect.Rebind(query), args...).Scan(&matches); err != nil {
				return nil, fmt.Errorf("probe text timeline participants: %w", err)
			}
			writeSnapshotField(hasher, snapshotFieldBytes(matches))
		}
		// A second edit can share a fresh millisecond stamp, so fence reads
		// within two milliseconds after that stamp.
		if recent {
			var nonce [16]byte
			if _, err := rand.Read(nonce[:]); err != nil {
				return nil, fmt.Errorf("generate text timeline revision nonce: %w", err)
			}
			writeSnapshotField(hasher, nonce[:])
		}

		if collectPage {
			query, args := e.sqliteConversationMessagesQuery(conversationID, scope.Filter)
			rows, err := tx.QueryContext(ctx, e.dialect.Rebind(query), args...)
			if err != nil {
				return nil, fmt.Errorf("query text timeline snapshot: %w", err)
			}
			defer func() { _ = rows.Close() }()
			page, err := scanMessageSummaries(rows)
			closeErr := rows.Close()
			if err != nil {
				return nil, fmt.Errorf("scan text timeline snapshot: %w", err)
			}
			if closeErr != nil {
				return nil, fmt.Errorf("close text timeline snapshot rows: %w", closeErr)
			}
			return page, nil
		}
		return nil, nil
	})
}

type textSnapshotRowScanner[T any] func(*sql.Rows) (T, []any, error)

func readSQLiteTextSnapshot[T any](
	ctx context.Context,
	e *SQLiteEngine,
	scope TextSnapshotScope,
	defaultLimit int,
	collectPage bool,
	scan textSnapshotRowScanner[T],
) ([]T, string, error) {
	return withSQLiteTextSnapshot(ctx, e, scope, func(tx *sql.Tx, hasher hash.Hash) ([]T, error) {
		query, args := e.sqliteTextSnapshotQuery(scope)
		rows, err := tx.QueryContext(ctx, e.dialect.Rebind(query), args...)
		if err != nil {
			return nil, fmt.Errorf("query text snapshot: %w", err)
		}
		defer func() { _ = rows.Close() }()

		var page []T
		limit := scope.Filter.Pagination.Limit
		if limit == 0 {
			limit = defaultLimit
		}
		offset := scope.Filter.Pagination.Offset
		rowIndex := 0
		for rows.Next() {
			row, fields, scanErr := scan(rows)
			if scanErr != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan text snapshot: %w", scanErr)
			}
			for _, field := range fields {
				writeSnapshotField(hasher, snapshotFieldBytes(field))
			}
			if collectPage && rowIndex >= offset && rowIndex-offset < limit {
				page = append(page, row)
			}
			rowIndex++
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate text snapshot: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("close text snapshot rows: %w", err)
		}
		return page, nil
	})
}

func withSQLiteTextSnapshot[T any](
	ctx context.Context, e *SQLiteEngine, scope TextSnapshotScope,
	read func(*sql.Tx, hash.Hash) ([]T, error),
) (page []T, revision string, err error) {
	tx, err := e.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, "", fmt.Errorf("begin text snapshot: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(); err == nil && rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			err = fmt.Errorf("finish text snapshot: %w", rollbackErr)
		}
	}()
	identity, err := textSnapshotFilterIdentity(scope)
	if err != nil {
		return nil, "", err
	}
	hasher := sha256.New()
	writeSnapshotField(hasher, identity)
	page, err = read(tx, hasher)
	if err != nil {
		return nil, "", err
	}
	if err := tx.Commit(); err != nil {
		return nil, "", fmt.Errorf("commit text snapshot: %w", err)
	}
	return page, "text-" + hex.EncodeToString(hasher.Sum(nil)), nil
}

func snapshotFieldBytes(value any) []byte {
	switch typed := value.(type) {
	case time.Time:
		return []byte(typed.UTC().Format(time.RFC3339Nano))
	case bool:
		if typed {
			return []byte("1")
		}
		return []byte("0")
	default:
		return fmt.Append(nil, typed)
	}
}

func scanTextConversationSnapshotRow(rows *sql.Rows) (ConversationRow, []any, error) {
	var row ConversationRow
	var lastAt sql.NullString
	var totalSize int64
	if err := rows.Scan(
		&row.ConversationID,
		&row.Title,
		&row.SourceType,
		&row.MessageCount,
		&row.ParticipantCount,
		&lastAt,
		&row.LastPreview,
		&totalSize,
	); err != nil {
		return ConversationRow{}, nil, err
	}
	if lastAt.Valid && lastAt.String != "" {
		if parsed, err := parseSQLiteTimestamp(lastAt.String); err == nil {
			row.LastMessageAt = parsed
		}
	}
	return row, []any{
		row.ConversationID,
		row.Title,
		row.SourceType,
		row.MessageCount,
		row.ParticipantCount,
		lastAt.String,
		row.LastPreview,
		totalSize,
	}, nil
}

func scanTextMessageSnapshotRow(rows *sql.Rows) (MessageSummary, []any, error) {
	var row MessageSummary
	var sentAt sql.NullTime
	var deletedAt sql.NullTime
	if err := rows.Scan(
		&row.ID,
		&row.SourceMessageID,
		&row.ConversationID,
		&row.SourceConversationID,
		&row.Subject,
		&row.Snippet,
		&row.FromEmail,
		&row.FromName,
		&row.FromPhone,
		&sentAt,
		&row.SizeEstimate,
		&row.HasAttachments,
		&row.HiddenTextPresent,
		&row.AttachmentCount,
		&deletedAt,
		&row.MessageType,
		&row.ConversationTitle,
	); err != nil {
		return MessageSummary{}, nil, err
	}
	if sentAt.Valid {
		row.SentAt = sentAt.Time
	}
	if deletedAt.Valid {
		row.DeletedAt = &deletedAt.Time
	}
	return row, []any{
		row.ID,
		row.SourceMessageID,
		row.ConversationID,
		row.SourceConversationID,
		row.Subject,
		row.Snippet,
		row.FromEmail,
		row.FromName,
		row.FromPhone,
		row.SentAt,
		row.SizeEstimate,
		row.HasAttachments,
		row.HiddenTextPresent,
		row.AttachmentCount,
		deletedAt.Time,
		row.MessageType,
		row.ConversationTitle,
	}, nil
}

func textSnapshotFilterIdentity(scope TextSnapshotScope) ([]byte, error) {
	filter := scope.Filter
	filter.Pagination = Pagination{}
	filter.ParticipantIDs = slices.Clone(filter.ParticipantIDs)
	slices.Sort(filter.ParticipantIDs)
	if filter.After != nil {
		value := filter.After.UTC()
		filter.After = &value
	}
	if filter.Before != nil {
		value := filter.Before.UTC()
		filter.Before = &value
	}
	// The identity is private cache metadata, not an external JSON contract.
	identity, err := json.Marshal(struct {
		ConversationID *int64
		Filter         TextFilter
	}{ConversationID: scope.ConversationID, Filter: filter}, json.Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("encode text snapshot scope: %w", err)
	}
	return identity, nil
}

func writeSnapshotField(hasher hash.Hash, value []byte) {
	_, _ = fmt.Fprintf(hasher, "%d:", len(value))
	_, _ = hasher.Write(value)
}

func (e *SQLiteEngine) sqliteTextSnapshotQuery(scope TextSnapshotScope) (string, []any) {
	where, args := buildSQLiteTextFilterConditions(e.dialect, scope.Filter)
	if scope.ConversationID == nil {
		where += " AND " + store.FullMessageWhere("m")
	}
	if scope.ConversationID != nil {
		where += " AND m.conversation_id = ?"
		args = append(args, *scope.ConversationID)
		direction := sqliteDirection(scope.Filter.SortDirection)
		return fmt.Sprintf(`
			SELECT
				m.id,
				COALESCE(m.source_message_id, ''),
				COALESCE(m.conversation_id, 0),
				COALESCE(c.source_conversation_id, ''),
				COALESCE(m.subject, ''),
				COALESCE(m.snippet, ''),
				%s,
				%s,
				%s,
				m.sent_at,
				COALESCE(m.size_estimate, 0),
				COALESCE(m.has_attachments, FALSE),
				m.hidden_text_present,
				COALESCE(m.attachment_count, 0),
				m.deleted_from_source_at,
				COALESCE(m.message_type, ''),
				COALESCE(c.title, '')
			FROM messages m
			LEFT JOIN participants p_sender ON p_sender.id = m.sender_id
			LEFT JOIN conversations c ON c.id = m.conversation_id
			WHERE %s
			ORDER BY m.sent_at %s, m.id %s
		`, eligibleParticipantEmailExpr("p_sender"), eligibleParticipantNameExpr("p_sender"), eligibleParticipantPhoneExpr("p_sender"), where, direction, direction), args
	}

	var orderBy string
	switch scope.Filter.SortField {
	case TextSortByCount:
		orderBy = "message_count"
	case TextSortByName:
		orderBy = "title"
	default:
		orderBy = "last_message_at"
	}
	convNames := whatsappChatNamesSQL(`
		SELECT cr.id AS conversation_id, cr.identifier AS account
		FROM conv_rows cr
		WHERE cr.conversation_type = 'direct_chat'
		  AND COALESCE(cr.title, '') = ''
		  AND cr.source_type = 'whatsapp'
	`, "conversation_participants", "participants", eligibleParticipantNameExpr("p"))
	orderBy += " " + sqliteDirection(scope.Filter.SortDirection) + ", cr.id DESC"
	args = append(slices.Clone(args), args...)
	return fmt.Sprintf(`
		WITH conv_rows AS (
			SELECT
				c.id,
				c.title,
				c.conversation_type,
				COALESCE(%s, '') AS source_label,
				s.source_type,
				s.identifier,
				COUNT(*) AS message_count,
				COUNT(DISTINCT COALESCE(m.sender_id, 0)) AS participant_count,
				COALESCE(CAST(MAX(m.sent_at) AS TEXT), '') AS last_message_at,
				COALESCE(
					(SELECT m.snippet FROM messages m
					 WHERE m.conversation_id = c.id
					   AND %s
					 ORDER BY m.sent_at DESC, m.id DESC LIMIT 1),
					''
				) AS last_preview,
				COALESCE(SUM(m.size_estimate), 0) AS total_size
			FROM conversations c
			JOIN messages m ON m.conversation_id = c.id
			LEFT JOIN sources s ON s.id = m.source_id
			WHERE %s
			GROUP BY c.id, c.title, c.conversation_type, s.display_name, s.source_type, s.identifier
		),
		conv_names AS (%s)
		SELECT
			cr.id,
			COALESCE(NULLIF(cr.title, ''), conv_names.name, '') AS title,
			cr.source_label AS source_type,
			cr.message_count,
			cr.participant_count,
			cr.last_message_at,
			cr.last_preview,
			cr.total_size
		FROM conv_rows cr
		LEFT JOIN conv_names ON conv_names.conversation_id = cr.id
		ORDER BY %s
	`, textSourceLabelExpr("s"), where, where, convNames, orderBy), args
}

// sqliteTimestampLayouts lists the datetime string formats emitted by SQLite
// and the go-sqlite3 driver. More specific formats come first.
var sqliteTimestampLayouts = []string{
	"2006-01-02 15:04:05.999999999-07:00",
	"2006-01-02T15:04:05.999999999-07:00",
	"2006-01-02 15:04:05.999999999-07",
	"2006-01-02 15:04:05-07",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05",
	"2006-01-02T15:04:05",
	"2006-01-02 15:04",
	"2006-01-02T15:04",
	"2006-01-02",
	time.RFC3339,
	time.RFC3339Nano,
}

// parseSQLiteTimestamp parses a datetime string from a SQLite aggregate
// (e.g., MAX(sent_at)) that the driver returns as a plain string rather
// than a time.Time value.
func parseSQLiteTimestamp(s string) (time.Time, error) {
	for _, layout := range sqliteTimestampLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognized SQLite timestamp %q", s)
}

// textMsgTypeFilter returns a SQL condition restricting to text message types.
// Uses the m. table alias used in text query methods.
func textMsgTypeFilter() string {
	return "m.message_type IN (" + TextMessageTypeSQLList + ")"
}

func sqliteDirection(d SortDirection) string {
	if d == SortAsc {
		return "ASC"
	}
	return "DESC"
}

func sqliteTextParticipantCondition(conversation string, participantIDs []int64) (string, []any) {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(participantIDs)), ",")
	condition := fmt.Sprintf(`(
			EXISTS (
				SELECT 1 FROM conversation_participants cp
				WHERE cp.conversation_id = %s
				  AND cp.participant_id IN (%s)
			)
			OR EXISTS (
				SELECT 1 FROM messages m_participant
				WHERE m_participant.conversation_id = %s
				  AND (
					m_participant.sender_id IN (%s)
					OR EXISTS (
						SELECT 1 FROM message_recipients mr_participant
						WHERE mr_participant.message_id = m_participant.id
						  AND mr_participant.participant_id IN (%s)
					)
				  )
			)
		)`, conversation, placeholders, conversation, placeholders, placeholders)
	args := make([]any, 0, 3*len(participantIDs))
	for range 3 {
		for _, id := range participantIDs {
			args = append(args, id)
		}
	}
	return condition, args
}

// buildSQLiteTextFilterConditions builds WHERE conditions from a TextFilter.
// All conditions use the m. prefix for the messages table.
func buildSQLiteTextFilterConditions(d querydialect.Dialect, filter TextFilter) (string, []any) {
	conditions := []string{textMsgTypeFilter(), store.LiveMessagesWhere("m", false)}
	var args []any

	if filter.SearchQuery != "" {
		if _, isPG := d.(querydialect.PostgreSQL); isPG {
			terms := strings.Fields(filter.SearchQuery)
			if len(terms) == 0 {
				conditions = append(conditions, "0 = 1")
			} else if cond, arg := d.BuildFTSTerm(terms); arg == "" {
				conditions = append(conditions, "0 = 1")
			} else {
				conditions = append(conditions, cond)
				args = append(args, arg)
			}
		} else {
			match := sanitizeTextSearchMatch(filter.SearchQuery)
			if match == "" {
				conditions = append(conditions, "0 = 1")
			} else {
				conditions = append(conditions, `EXISTS (
				SELECT 1 FROM messages_fts fts
				WHERE fts.rowid = m.id AND fts.messages_fts MATCH ?
			)`)
				args = append(args, match)
			}
		}
	}

	if filter.SourceID != nil {
		conditions = append(conditions, "m.source_id = ?")
		args = append(args, *filter.SourceID)
	}
	if len(filter.ParticipantIDs) > 0 {
		condition, participantArgs := sqliteTextParticipantCondition("m.conversation_id", filter.ParticipantIDs)
		conditions = append(conditions, condition)
		args = append(args, participantArgs...)
	}
	if filter.ContactPhone != "" {
		conditions = append(conditions, `EXISTS (
			SELECT 1 FROM participants p_cp
			WHERE p_cp.id = COALESCE(m.sender_id,
				(SELECT mr_fb.participant_id FROM message_recipients mr_fb
				 WHERE mr_fb.message_id = m.id AND mr_fb.recipient_type = 'from'
				 LIMIT 1))
			  AND `+eligibleTextContactExpr(d, "p_cp")+` = ?
		)`)
		args = append(args, filter.ContactPhone)
	}
	if filter.ContactName != "" {
		conditions = append(conditions, `EXISTS (
			SELECT 1 FROM participants p_cn
			WHERE p_cn.id = COALESCE(m.sender_id,
				(SELECT mr_fb.participant_id FROM message_recipients mr_fb
				 WHERE mr_fb.message_id = m.id AND mr_fb.recipient_type = 'from'
				 LIMIT 1))
			  AND `+eligibleParticipantNameExpr("p_cn")+` = ?
		)`)
		args = append(args, filter.ContactName)
	}
	if filter.SourceType != "" {
		conditions = append(conditions, `EXISTS (
			SELECT 1 FROM sources s_st
			WHERE s_st.id = m.source_id AND `+textSourceLabelExpr("s_st")+` = ?
		)`)
		args = append(args, filter.SourceType)
	}
	if filter.Label != "" {
		conditions = append(conditions, `EXISTS (
			SELECT 1 FROM message_labels ml_lf
			JOIN labels lbl_lf ON lbl_lf.id = ml_lf.label_id
			WHERE ml_lf.message_id = m.id
			  AND `+exactLabelCondition(d, "lbl_lf.name")+`
		)`)
		args = append(args, filter.Label)
	}
	if filter.TimeRange.Period != "" {
		granularity := filter.TimeRange.Granularity
		if granularity == TimeYear && len(filter.TimeRange.Period) > 4 {
			switch len(filter.TimeRange.Period) {
			case 7:
				granularity = TimeMonth
			case 10:
				granularity = TimeDay
			}
		}
		timeExprStr := d.TimeTruncExpression("m.sent_at", textTimeGranularityName(granularity))
		conditions = append(conditions, timeExprStr+" = ?")
		args = append(args, filter.TimeRange.Period)
	}
	if filter.After != nil {
		conditions = append(conditions, d.DateComparison("m.sent_at", ">="))
		args = append(args, d.DateParam(*filter.After))
	}
	if filter.Before != nil {
		conditions = append(conditions, d.DateComparison("m.sent_at", "<"))
		args = append(args, d.DateParam(*filter.Before))
	}

	return strings.Join(conditions, " AND "), args
}

// ListConversations returns conversations matching the filter.
func (e *SQLiteEngine) ListConversations(
	ctx context.Context, filter TextFilter,
) ([]ConversationRow, error) {
	query, args := e.sqliteTextSnapshotQuery(TextSnapshotScope{Filter: filter})

	limit := filter.Pagination.Limit
	if limit == 0 {
		limit = 100
	}

	query += " LIMIT ? OFFSET ?"
	args = append(args, limit, filter.Pagination.Offset)

	rows, err := e.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list conversations: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var results []ConversationRow
	for rows.Next() {
		var row ConversationRow
		var lastAtStr sql.NullString
		var totalSize int64
		if err := rows.Scan(
			&row.ConversationID,
			&row.Title,
			&row.SourceType,
			&row.MessageCount,
			&row.ParticipantCount,
			&lastAtStr,
			&row.LastPreview,
			&totalSize,
		); err != nil {
			return nil, fmt.Errorf("scan conversation: %w", err)
		}
		// MAX(sent_at) returns a string from SQLite; parse it manually so that
		// the scan works regardless of column affinity on the aggregated value.
		if lastAtStr.Valid && lastAtStr.String != "" {
			if t, err := parseSQLiteTimestamp(lastAtStr.String); err == nil {
				row.LastMessageAt = t
			}
		}
		results = append(results, row)
	}
	return results, rows.Err()
}

func eligibleTextContactIdentifierExpr(d querydialect.Dialect, alias string) string {
	identWhere := store.FullParticipantIdentifierWhereSQLite("pi_tc")
	if _, isPG := d.(querydialect.PostgreSQL); isPG {
		identWhere = store.FullParticipantIdentifierWherePostgres("pi_tc")
	}
	observedUsername := `(SELECT NULLIF(TRIM(COALESCE(NULLIF(TRIM(pco_tc.original_value), ''), pco_tc.normalized_value)), '') ` +
		`FROM participant_contact_observations pco_tc ` +
		`WHERE pco_tc.participant_id = ` + alias + `.id ` +
		`AND pco_tc.address_kind = 'username' ` +
		`AND pco_tc.active_until IS NULL AND pco_tc.superseded_at IS NULL ` +
		`AND TRIM(COALESCE(NULLIF(TRIM(pco_tc.original_value), ''), pco_tc.normalized_value, '')) <> '' ` +
		`AND ` + store.FullObservationWhere("pco_tc") + ` ` +
		`ORDER BY pco_tc.id DESC LIMIT 1)`
	identifierUsername := `(SELECT NULLIF(TRIM(COALESCE(NULLIF(TRIM(pi_tc.display_value), ''), pi_tc.identifier_value)), '') ` +
		`FROM participant_identifiers pi_tc ` +
		`WHERE pi_tc.participant_id = ` + alias + `.id ` +
		`AND pi_tc.identifier_type = 'username' ` +
		`AND TRIM(COALESCE(NULLIF(TRIM(pi_tc.display_value), ''), pi_tc.identifier_value, '')) <> '' ` +
		`AND ` + identWhere + ` ` +
		`ORDER BY COALESCE(pi_tc.is_primary, FALSE) DESC, pi_tc.identifier_value LIMIT 1)`
	return "COALESCE(" + observedUsername + ", " + identifierUsername + ")"
}

// eligibleTextContactExpr keeps contact grouping and filtering on the same
// eligible key: phone, then email, then display name, then username or stored
// identifier, returning NULL for completely unnamed participants.
func eligibleTextContactExpr(d querydialect.Dialect, alias string) string {
	return "COALESCE(NULLIF(TRIM(" + eligibleParticipantPhoneExpr(alias) + "), ''), " +
		"NULLIF(TRIM(" + eligibleParticipantEmailExpr(alias) + "), ''), " +
		"NULLIF(" + eligibleParticipantNameExpr(alias) + ", ''), " +
		eligibleTextContactIdentifierExpr(d, alias) + ")"
}

// textAggSQLiteDimension returns the dimension definition for a text aggregate view.
func textAggSQLiteDimension(
	d querydialect.Dialect, view TextViewType, granularity TimeGranularity,
) (aggDimension, error) {
	switch view {
	case TextViewContacts:
		keyExpr := eligibleTextContactExpr(d, "p_agg")
		senderJoin := `JOIN participants p_agg ON p_agg.id = COALESCE(m.sender_id,
			(SELECT mr_fb.participant_id FROM message_recipients mr_fb
			 WHERE mr_fb.message_id = m.id AND mr_fb.recipient_type = 'from'
			 LIMIT 1))`
		return aggDimension{
			keyExpr:   keyExpr,
			joins:     senderJoin,
			whereExpr: keyExpr + " IS NOT NULL",
		}, nil
	case TextViewContactNames:
		nameExpr := "NULLIF(" + eligibleParticipantNameExpr("p_agg") + ", '')"
		senderJoin := `JOIN participants p_agg ON p_agg.id = COALESCE(m.sender_id,
			(SELECT mr_fb.participant_id FROM message_recipients mr_fb
			 WHERE mr_fb.message_id = m.id AND mr_fb.recipient_type = 'from'
			 LIMIT 1))`
		return aggDimension{
			keyExpr:   nameExpr,
			joins:     senderJoin,
			whereExpr: nameExpr + " IS NOT NULL",
		}, nil
	case TextViewSources:
		sourceExpr := textSourceLabelExpr("s_agg")
		return aggDimension{
			keyExpr:   sourceExpr,
			joins:     "JOIN sources s_agg ON s_agg.id = m.source_id",
			whereExpr: sourceExpr + " IS NOT NULL",
		}, nil
	case TextViewLabels:
		return aggDimensionForView(d, ViewLabels, granularity)
	case TextViewTime:
		timeExprStr := d.TimeTruncExpression("m.sent_at", textTimeGranularityName(granularity))
		return aggDimension{
			keyExpr:   timeExprStr,
			joins:     "",
			whereExpr: "m.sent_at IS NOT NULL",
		}, nil
	default:
		return aggDimension{}, fmt.Errorf("unsupported text view type: %v", view)
	}
}

// TextAggregate aggregates text messages by the given view type.
func (e *SQLiteEngine) TextAggregate(
	ctx context.Context,
	viewType TextViewType,
	opts TextAggregateOptions,
) ([]AggregateRow, error) {
	dim, err := textAggSQLiteDimension(e.dialect, viewType, opts.EffectiveTimeGranularity())
	if err != nil {
		return nil, err
	}

	filter := opts.Drill.Filter()
	filter.SourceID, filter.After, filter.Before = opts.SourceID, opts.After, opts.Before
	where, args := buildSQLiteTextFilterConditions(e.dialect, filter)
	conditions := []string{where, store.FullMessageWhere("m")}
	if opts.SearchQuery != "" {
		likeTerm := "%" + escapeSQLiteLike(opts.SearchQuery) + "%"
		conditions = append(conditions, "("+foldedContainsExpression(e.dialect, "m.subject")+" OR "+foldedContainsExpression(e.dialect, "m.snippet")+")")
		args = append(args, likeTerm, likeTerm)
	}

	aggOpts := AggregateOptions{
		SortField:       textSortFieldToSortField(opts.SortField),
		SortDirection:   opts.SortDirection,
		Limit:           opts.Limit,
		TimeGranularity: opts.TimeGranularity,
	}

	sort, err := sortClause(aggOpts)
	if err != nil {
		return nil, err
	}

	limit := aggOpts.Limit
	if limit == 0 {
		limit = 100
	}

	query := buildAggregateSQL(dim, "", conditions, sort)
	args = append(args, limit)
	return e.executeAggregateQuery(ctx, query, args)
}

// ListConversationMessages returns messages within a conversation,
// ordered chronologically (ASC) for timeline display.
func (e *SQLiteEngine) ListConversationMessages(
	ctx context.Context, convID int64, filter TextFilter,
) ([]MessageSummary, error) {
	query, args := e.sqliteConversationMessagesQuery(convID, filter)

	rows, err := e.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list conversation messages: %w", err)
	}
	defer func() { _ = rows.Close() }()

	return scanMessageSummaries(rows)
}

func (e *SQLiteEngine) sqliteConversationMessagesQuery(convID int64, filter TextFilter) (string, []any) {
	where, args := buildSQLiteTextFilterConditions(e.dialect, filter)
	where += " AND m.conversation_id = ?"
	args = append(args, convID)

	limit := filter.Pagination.Limit
	if limit == 0 {
		limit = 500
	}

	query := fmt.Sprintf(`
		SELECT
			m.id,
			COALESCE(m.source_message_id, '') AS source_message_id,
			COALESCE(m.conversation_id, 0) AS conversation_id,
			COALESCE(c.source_conversation_id, '') AS source_conversation_id,
			COALESCE(m.subject, '') AS subject,
			COALESCE(m.snippet, '') AS snippet,
			%s AS from_email,
			%s AS from_name,
			%s AS from_phone,
			m.sent_at,
			COALESCE(m.size_estimate, 0) AS size_estimate,
			COALESCE(m.has_attachments, FALSE) AS has_attachments,
			m.hidden_text_present,
			COALESCE(m.attachment_count, 0) AS attachment_count,
			m.deleted_from_source_at,
			COALESCE(m.message_type, '') AS message_type,
			COALESCE(c.title, '') AS conv_title
		FROM messages m
		LEFT JOIN participants p_sender ON p_sender.id = m.sender_id
		LEFT JOIN conversations c ON c.id = m.conversation_id
		WHERE %s
		ORDER BY m.sent_at %s, m.id %s
		LIMIT ? OFFSET ?
	`, eligibleParticipantEmailExpr("p_sender"), eligibleParticipantNameExpr("p_sender"), eligibleParticipantPhoneExpr("p_sender"), where, sqliteDirection(filter.SortDirection), sqliteDirection(filter.SortDirection))

	args = append(args, limit, filter.Pagination.Offset)

	return query, args
}

// sanitizeTextSearchMatch tokenizes a raw user query and builds an FTS5
// MATCH argument via the store SQLite dialect's BuildFTSArg, which quotes
// each term for prefix match and drops tokens the FTS5 tokenizer would
// discard. It returns "" when the query has no usable tokens (empty or
// punctuation-only input), signaling the caller to return zero rows rather
// than dispatch a MATCH that the FTS5 parser rejects with a syntax error.
// Both the SQLite and DuckDB text engines run the same messages_fts MATCH
// against SQLite, so they share this single sanitizer.
func sanitizeTextSearchMatch(query string) string {
	return (&store.SQLiteDialect{}).BuildFTSArg(strings.Fields(query))
}

// sqliteFTSTextSearch runs the messages_fts text search both engines share.
func sqliteFTSTextSearch(
	ctx context.Context, db *sql.DB, match string, sourceID *int64, limit, offset int,
) ([]MessageSummary, error) {
	if limit == 0 {
		limit = 50
	}

	conditions, args := appendSourceFilter(
		[]string{"fts.messages_fts MATCH ?", textMsgTypeFilter(), store.LiveMessagesWhere("m", true), store.FullMessageWhere("m")},
		[]any{match}, "m.", sourceID, nil,
	)

	sqlQuery := fmt.Sprintf(`
		SELECT
			m.id,
			COALESCE(m.source_message_id, '') AS source_message_id,
			COALESCE(m.conversation_id, 0) AS conversation_id,
			'' AS source_conversation_id,
			COALESCE(m.subject, '') AS subject,
			COALESCE(m.snippet, '') AS snippet,
			%s AS from_email,
			%s AS from_name,
			%s AS from_phone,
			m.sent_at,
			COALESCE(m.size_estimate, 0) AS size_estimate,
			COALESCE(m.has_attachments, FALSE) AS has_attachments,
			m.hidden_text_present,
			COALESCE(m.attachment_count, 0) AS attachment_count,
			m.deleted_from_source_at,
			COALESCE(m.message_type, '') AS message_type,
			COALESCE(c.title, '') AS conv_title
		FROM messages_fts fts
		JOIN messages m ON m.id = fts.rowid
		LEFT JOIN participants p ON p.id = m.sender_id
		LEFT JOIN conversations c ON c.id = m.conversation_id
		WHERE %s
		ORDER BY m.sent_at DESC
		LIMIT ? OFFSET ?
	`, eligibleParticipantEmailExpr("p"), eligibleParticipantNameExpr("p"), eligibleParticipantPhoneExpr("p"), strings.Join(conditions, " AND "))

	rows, err := db.QueryContext(ctx, sqlQuery, append(args, limit, offset)...)
	if err != nil {
		return nil, fmt.Errorf("text search: %w", err)
	}
	defer func() { _ = rows.Close() }()

	return scanMessageSummaries(rows)
}

// postgresTextSearch runs full-text search over text messages via search_fts.
func (e *SQLiteEngine) postgresTextSearch(
	ctx context.Context, query string, sourceID *int64, limit, offset int,
) ([]MessageSummary, error) {
	terms := strings.Fields(query)
	if len(terms) == 0 {
		return nil, nil
	}
	cond, arg := e.dialect.BuildFTSTerm(terms)
	if arg == "" {
		return nil, nil
	}
	if !e.hasFTSTable(ctx) {
		return nil, nil
	}
	if limit == 0 {
		limit = 50
	}

	conditions, args := appendSourceFilter(
		[]string{cond, textMsgTypeFilter(), store.LiveMessagesWhere("m", true), store.FullMessageWhere("m")},
		[]any{arg}, "m.", sourceID, nil,
	)

	sqlQuery := fmt.Sprintf(`
		SELECT
			m.id,
			COALESCE(m.source_message_id, '') AS source_message_id,
			COALESCE(m.conversation_id, 0) AS conversation_id,
			COALESCE(c.source_conversation_id, '') AS source_conversation_id,
			COALESCE(m.subject, '') AS subject,
			COALESCE(m.snippet, '') AS snippet,
			%s AS from_email,
			%s AS from_name,
			%s AS from_phone,
			m.sent_at,
			COALESCE(m.size_estimate, 0) AS size_estimate,
			COALESCE(m.has_attachments, FALSE) AS has_attachments,
			m.hidden_text_present,
			COALESCE(m.attachment_count, 0) AS attachment_count,
			m.deleted_from_source_at,
			COALESCE(m.message_type, '') AS message_type,
			COALESCE(c.title, '') AS conv_title
		FROM messages m
		LEFT JOIN participants p ON p.id = m.sender_id
		LEFT JOIN conversations c ON c.id = m.conversation_id
		WHERE %s
		ORDER BY m.sent_at DESC
		LIMIT ? OFFSET ?
	`, eligibleParticipantEmailExpr("p"), eligibleParticipantNameExpr("p"), eligibleParticipantPhoneExpr("p"), strings.Join(conditions, " AND "))

	rows, err := e.QueryContext(ctx, sqlQuery, append(args, limit, offset)...)
	if err != nil {
		return nil, fmt.Errorf("text search: %w", err)
	}
	defer func() { _ = rows.Close() }()

	return scanMessageSummaries(rows)
}

// TextSearch performs plain full-text search over text messages.
// Uses FTS5 on SQLite or search_fts on PostgreSQL; returns empty results when
// FTS is unavailable.
func (e *SQLiteEngine) TextSearch(
	ctx context.Context, query string, sourceID *int64, limit, offset int,
) ([]MessageSummary, error) {
	if _, isPG := e.dialect.(querydialect.PostgreSQL); isPG {
		return e.postgresTextSearch(ctx, query, sourceID, limit, offset)
	}
	match := sanitizeTextSearchMatch(query)
	if match == "" {
		return nil, nil
	}
	if !e.hasFTSTable(ctx) {
		return nil, nil
	}
	return sqliteFTSTextSearch(ctx, e.db, match, sourceID, limit, offset)
}

// GetTextStats returns aggregate stats for text messages.
func (e *SQLiteEngine) GetTextStats(
	ctx context.Context, opts TextStatsOptions,
) (*TotalStats, error) {
	stats := &TotalStats{}

	filter := opts.Drill.Filter()
	filter.SourceID = opts.SourceID
	where, args := buildSQLiteTextFilterConditions(e.dialect, filter)
	conditions := []string{where, store.FullMessageWhere("m")}
	if opts.SearchQuery != "" {
		likeTerm := "%" + escapeSQLiteLike(opts.SearchQuery) + "%"
		conditions = append(conditions, "("+foldedContainsExpression(e.dialect, "m.subject")+" OR "+foldedContainsExpression(e.dialect, "m.snippet")+")")
		args = append(args, likeTerm, likeTerm)
	}

	whereClause := strings.Join(conditions, " AND ")

	msgQuery := fmt.Sprintf(`
		SELECT
			COUNT(*) AS message_count,
			COALESCE(SUM(CASE WHEN m.deleted_from_source_at IS NULL THEN 1 ELSE 0 END), 0) AS active_count,
			COALESCE(SUM(CASE WHEN m.deleted_from_source_at IS NOT NULL THEN 1 ELSE 0 END), 0) AS source_deleted_count,
			COALESCE(SUM(m.size_estimate), 0) AS total_size,
			COUNT(DISTINCT m.source_id) AS account_count
		FROM messages m
		WHERE %s
	`, whereClause)

	if err := e.QueryRowContext(ctx, msgQuery, args...).Scan(
		&stats.MessageCount,
		&stats.ActiveMessageCount,
		&stats.SourceDeletedMessageCount,
		&stats.TotalSize,
		&stats.AccountCount,
	); err != nil {
		return nil, fmt.Errorf("text stats query: %w", err)
	}

	attQuery := fmt.Sprintf(`
		SELECT
			COUNT(*) AS attachment_count,
			COALESCE(SUM(a.size), 0) AS attachment_size
		FROM attachments a
		JOIN messages m ON m.id = a.message_id
		WHERE %s
	`, whereClause)

	if err := e.QueryRowContext(ctx, attQuery, args...).Scan(
		&stats.AttachmentCount,
		&stats.AttachmentSize,
	); err != nil {
		return nil, fmt.Errorf("text attachment stats query: %w", err)
	}

	labelQuery := fmt.Sprintf(`
		SELECT COUNT(DISTINCT `+e.dialect.UnicodeLowerExpression("lbl.name")+`)
		FROM messages m
		JOIN message_labels ml ON ml.message_id = m.id
		JOIN labels lbl ON lbl.id = ml.label_id
		WHERE %s
	`, whereClause)

	if err := e.QueryRowContext(ctx, labelQuery, args...).Scan(
		&stats.LabelCount,
	); err != nil {
		stats.LabelCount = 0
	}

	return stats, nil
}
