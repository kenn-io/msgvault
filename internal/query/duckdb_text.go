package query

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/parquetviews"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
)

// Compile-time interface assertion.
var _ TextEngine = (*DuckDBEngine)(nil)
var _ TextSnapshotter = (*DuckDBEngine)(nil)
var _ TextSnapshotReader = (*DuckDBEngine)(nil)

// TextSnapshotRevision returns the identity for the data source that serves
// the requested page. Conversation timelines use live SQLite metadata when
// available, while conversation lists use the committed analytics cache.
func (e *DuckDBEngine) TextSnapshotRevision(
	ctx context.Context, scope TextSnapshotScope,
) (string, error) {
	if scope.ConversationID != nil && e.sqliteEngine != nil {
		return e.sqliteEngine.TextSnapshotRevision(ctx, scope)
	}

	release, err := e.AcquireCacheRead(ctx)
	if err != nil {
		return "", err
	}
	defer release()

	return e.textCacheRevision()
}

func (e *DuckDBEngine) textCacheRevision() (string, error) {
	state, err := cachepub.ReadCacheSyncState(e.analyticsDir)
	if err != nil {
		return "", fmt.Errorf("read text snapshot revision: %w", err)
	}
	return state.Revision(), nil
}

// textTypeFilter returns a SQL condition restricting to text message types.
func textTypeFilter() string {
	return "msg.message_type IN (" + TextMessageTypeSQLList + ")"
}

// textFromSender picks one sender per message from its 'from' rows. Grouping
// and filtering both use it, so a row's drill lists the messages it counted.
const textFromSender = `SELECT message_id, MIN(participant_id) AS participant_id
	FROM mr WHERE recipient_type = 'from' GROUP BY message_id`

// textSenderJoin resolves the sending participant (p_sender) for each text
// message. The sender lives on either messages.sender_id (iMessage/SMS,
// Messenger) or a message_recipients row of type 'from', so we COALESCE the
// two. The 'from' lookup uses an uncorrelated derived table joined on
// message_id rather than a correlated scalar subquery in the JOIN ON clause:
// DuckDB cannot push the message_type filter through a correlated join and
// instead evaluates it across the entire (email-dominated) messages dataset,
// exhausting memory. The derived table optimizes cleanly.
const textSenderJoin = `LEFT JOIN (` + textFromSender + `) fr ON fr.message_id = msg.id
		JOIN p p_sender ON p_sender.id = COALESCE(msg.sender_id, fr.participant_id)`

// textSenderCondition matches messages whose sender satisfies match, a
// condition on p_filter with one argument, bound twice. The matching senders
// are found once per query: a subquery tied to each message is far slower.
func textSenderCondition(match string) string {
	senders := "SELECT p_filter.id FROM p p_filter WHERE " + match
	return `(msg.sender_id IN (` + senders + `)
		OR (msg.sender_id IS NULL AND msg.id IN (
			SELECT fr.message_id FROM (` + textFromSender + `) fr
			WHERE fr.participant_id IN (` + senders + `))))`
}

func duckDBTextContactIdentifierExpr(alias string) string {
	return `(SELECT NULLIF(TRIM(COALESCE(NULLIF(TRIM(pi_tc.display_value), ''), pi_tc.identifier_value)), '') ` +
		`FROM participant_identifiers pi_tc ` +
		`WHERE pi_tc.participant_id = ` + alias + `.id ` +
		`AND pi_tc.identifier_type = 'username' ` +
		`AND TRIM(COALESCE(NULLIF(TRIM(pi_tc.display_value), ''), pi_tc.identifier_value, '')) <> '' ` +
		`ORDER BY COALESCE(pi_tc.is_primary, FALSE) DESC, pi_tc.identifier_value LIMIT 1)`
}

// duckDBTextContactExpr keeps DuckDB contact grouping and filtering on the
// same key: phone, then email, then display name, then username or stored
// identifier, returning NULL for completely unnamed participants.
func duckDBTextContactExpr(alias string) string {
	return "COALESCE(NULLIF(TRIM(" + alias + ".phone_number), ''), " +
		"NULLIF(TRIM(" + alias + ".email_address), ''), " +
		"NULLIF(" + participantNameExpr(alias) + ", ''), " +
		duckDBTextContactIdentifierExpr(alias) + ")"
}

// buildTextFilterConditions builds WHERE conditions from a TextFilter.
// All conditions use the msg. prefix and assume the standard parquetCTEs.
func (e *DuckDBEngine) buildTextFilterConditions(
	filter TextFilter,
) (string, []any) {
	conditions := []string{textTypeFilter()}
	var args []any

	if filter.SourceID != nil {
		conditions = append(conditions, "msg.source_id = ?")
		args = append(args, *filter.SourceID)
	}
	if len(filter.ParticipantIDs) > 0 {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(filter.ParticipantIDs)), ",")
		conditions = append(conditions, `(
			EXISTS (
				SELECT 1 FROM cp
				WHERE cp.conversation_id = msg.conversation_id
				  AND cp.participant_id IN (`+placeholders+`)
			)
			OR EXISTS (
				SELECT 1 FROM msg msg_participant
				WHERE msg_participant.conversation_id = msg.conversation_id
				  AND (
					msg_participant.sender_id IN (`+placeholders+`)
					OR EXISTS (
						SELECT 1 FROM mr mr_participant
						WHERE mr_participant.message_id = msg_participant.id
						  AND mr_participant.participant_id IN (`+placeholders+`)
					)
				  )
			)
		)`)
		for range 3 {
			for _, id := range filter.ParticipantIDs {
				args = append(args, id)
			}
		}
	}
	if filter.ContactPhone != "" {
		conditions = append(conditions, textSenderCondition(
			duckDBTextContactExpr("p_filter")+" = ?"))
		args = append(args, filter.ContactPhone, filter.ContactPhone)
	}
	if filter.ContactName != "" {
		conditions = append(conditions, textSenderCondition(
			participantNameExpr("p_filter")+" = ?"))
		args = append(args, filter.ContactName, filter.ContactName)
	}
	if filter.SourceType != "" {
		conditions = append(conditions, `EXISTS (
			SELECT 1 FROM src
			WHERE src.id = msg.source_id AND `+textSourceLabelExpr("src")+` = ?
		)`)
		args = append(args, filter.SourceType)
	}
	if filter.Label != "" {
		conditions = append(conditions, `EXISTS (
			SELECT 1 FROM ml
			JOIN lbl ON lbl.id = ml.label_id
			WHERE ml.message_id = msg.id
			  AND lbl.name ILIKE ? ESCAPE '\'
		)`)
		args = append(args, escapeILIKE(filter.Label))
	}
	if filter.TimeRange.Period != "" {
		g := inferTimeGranularity(
			filter.TimeRange.Granularity, filter.TimeRange.Period,
		)
		conditions = append(conditions,
			timeExpr(g)+" = ?")
		args = append(args, filter.TimeRange.Period)
	}
	if filter.After != nil {
		conditions = append(conditions,
			"msg.sent_at >= CAST(? AS TIMESTAMP)")
		args = append(args,
			DuckDBDateParam(*filter.After))
	}
	if filter.Before != nil {
		conditions = append(conditions,
			"msg.sent_at < CAST(? AS TIMESTAMP)")
		args = append(args,
			DuckDBDateParam(*filter.Before))
	}

	return strings.Join(conditions, " AND "), args
}

// ListConversations returns conversations matching the filter,
// aggregating stats from the messages Parquet table.
func (e *DuckDBEngine) ListConversations(
	ctx context.Context, filter TextFilter,
) ([]ConversationRow, error) {
	release, err := e.AcquireQuerySlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return e.listConversations(ctx, filter)
}

// ListConversationsSnapshot holds one committed cache generation while it
// reads both the page and its revision.
func (e *DuckDBEngine) ListConversationsSnapshot(
	ctx context.Context, filter TextFilter,
) ([]ConversationRow, string, error) {
	release, err := e.AcquireQuerySlot(ctx)
	if err != nil {
		if e.useLiveSQL(err) {
			return e.sqliteEngine.ListConversationsSnapshot(ctx, filter)
		}
		return nil, "", err
	}
	defer release()
	revision, err := e.textCacheRevision()
	if err != nil {
		return nil, "", err
	}
	rows, err := e.listConversations(ctx, filter)
	return rows, revision, err
}

func (e *DuckDBEngine) listConversations(
	ctx context.Context, filter TextFilter,
) ([]ConversationRow, error) {
	where, args := e.buildTextFilterConditions(filter)

	// Sort clause.
	var orderBy string
	switch filter.SortField {
	case TextSortByCount:
		orderBy = "message_count"
	case TextSortByName:
		orderBy = "title"
	default: // TextSortByLastMessage
		orderBy = "last_message_at"
	}
	if filter.SortDirection == SortAsc {
		orderBy += " ASC"
	} else {
		orderBy += " DESC"
	}
	// Append the unique conversation PK as a tiebreaker so conversations
	// sharing the primary sort key (e.g. identical last_message_at) get a
	// total, stable order across LIMIT/OFFSET pages. conv.id is selectable in
	// the outer SELECT. [C3]
	orderBy += ", conv.id DESC"

	limit := filter.Pagination.Limit
	if limit == 0 {
		limit = 100
	}

	convNames := whatsappChatNamesSQL(`
		SELECT conv.id AS conversation_id, src.account_email AS account
		FROM conv_stats cs
		JOIN conv ON conv.id = cs.conversation_id
		JOIN src ON src.id = cs.source_id
		WHERE conv.conversation_type = 'direct_chat'
		  AND COALESCE(conv.title, '') = ''
		  AND src.source_type = 'whatsapp'
	`, "cp", "p", participantNameExpr("p"))

	query := fmt.Sprintf(`
		WITH %s,
		conv_stats AS (
			SELECT
				msg.conversation_id,
				COUNT(*) AS message_count,
				COUNT(DISTINCT COALESCE(msg.sender_id, 0)) AS participant_count,
				MAX(msg.sent_at) AS last_message_at,
				COALESCE(SUM(CAST(msg.size_estimate AS BIGINT)), 0) AS total_size,
				FIRST(msg.snippet ORDER BY msg.sent_at DESC, msg.id DESC) AS last_preview,
				FIRST(msg.source_id) AS source_id
			FROM msg
			WHERE %s
			GROUP BY msg.conversation_id
		),
		conv_names AS (%s)
		SELECT
			conv.id,
			COALESCE(NULLIF(conv.title, ''), conv_names.name, '') AS title,
			COALESCE(`+textSourceLabelExpr("src")+`, '') AS source_type,
			cs.message_count,
			cs.participant_count,
			cs.last_message_at,
			COALESCE(cs.last_preview, '') AS last_preview
		FROM conv_stats cs
		JOIN conv ON conv.id = cs.conversation_id
		LEFT JOIN src ON src.id = cs.source_id
		LEFT JOIN conv_names ON conv_names.conversation_id = conv.id
		ORDER BY %s
		LIMIT ? OFFSET ?
	`, e.parquetCTEs(), where, convNames, orderBy)

	args = append(args, limit, filter.Pagination.Offset)

	rows, err := e.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list conversations: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var results []ConversationRow
	for rows.Next() {
		var row ConversationRow
		var lastAt sql.NullTime
		if err := rows.Scan(
			&row.ConversationID,
			&row.Title,
			&row.SourceType,
			&row.MessageCount,
			&row.ParticipantCount,
			&lastAt,
			&row.LastPreview,
		); err != nil {
			return nil, fmt.Errorf("scan conversation: %w", err)
		}
		if lastAt.Valid {
			row.LastMessageAt = lastAt.Time
		}
		results = append(results, row)
	}
	return results, rows.Err()
}

// textAggViewDef returns the aggregate query definition for a text view type.
func textAggViewDef(
	view TextViewType, granularity TimeGranularity,
) (aggViewDef, error) {
	switch view {
	case TextViewContacts:
		keyExpr := duckDBTextContactExpr("p_sender")
		return aggViewDef{
			keyExpr:    keyExpr,
			joinClause: textSenderJoin,
			nullGuard:  keyExpr + " IS NOT NULL",
		}, nil
	case TextViewContactNames:
		nameExpr := participantNameExpr("p_sender")
		return aggViewDef{
			keyExpr:    nameExpr,
			joinClause: textSenderJoin,
			nullGuard:  nameExpr + " IS NOT NULL",
		}, nil
	case TextViewSources:
		sourceExpr := textSourceLabelExpr("src")
		return aggViewDef{
			keyExpr:    sourceExpr,
			joinClause: "JOIN src ON src.id = msg.source_id",
			nullGuard:  sourceExpr + " IS NOT NULL",
		}, nil
	case TextViewLabels:
		return getViewDef(ViewLabels, granularity, "")
	case TextViewTime:
		return aggViewDef{
			keyExpr:   timeExpr(granularity),
			nullGuard: "msg.sent_at IS NOT NULL",
		}, nil
	default:
		return aggViewDef{},
			fmt.Errorf("unsupported text view type: %v", view)
	}
}

// TextAggregate aggregates text messages by the given view type.
func (e *DuckDBEngine) TextAggregate(
	ctx context.Context,
	viewType TextViewType,
	opts TextAggregateOptions,
) ([]AggregateRow, error) {
	// Gate here, not in the shared runAggregation helper: Aggregate and
	// SubAggregate already hold a slot when they reach it.
	release, err := e.AcquireQuerySlot(ctx)
	if err != nil {
		if e.useLiveSQL(err) {
			return e.sqliteEngine.TextAggregate(ctx, viewType, opts)
		}
		return nil, err
	}
	defer release()

	def, err := textAggViewDef(viewType, opts.EffectiveTimeGranularity())
	if err != nil {
		return nil, err
	}

	filter := opts.Drill.Filter()
	filter.SourceID, filter.After, filter.Before = opts.SourceID, opts.After, opts.Before
	where, args := e.buildTextFilterConditions(filter)
	conditions := []string{where}

	// Search filter on key columns.
	if opts.SearchQuery != "" {
		searchConds, searchArgs := e.buildAggregateSearchConditions(
			search.Parse(opts.SearchQuery), def.keyColumns...)
		conditions = append(conditions, searchConds...)
		args = append(args, searchArgs...)
	}

	whereClause := strings.Join(conditions, " AND ")

	aggOpts := AggregateOptions{
		SortField:       textSortFieldToSortField(opts.SortField),
		SortDirection:   opts.SortDirection,
		Limit:           opts.Limit,
		TimeGranularity: opts.TimeGranularity,
	}

	return e.runAggregation(ctx, def, whereClause, args, aggOpts)
}

// ListConversationMessages returns messages within a conversation,
// ordered chronologically (ASC) for timeline display.
func (e *DuckDBEngine) ListConversationMessages(
	ctx context.Context, convID int64, filter TextFilter,
) ([]MessageSummary, error) {
	// Use SQLite directly when available so timeline metadata reflects the
	// live archive. List pages intentionally exclude message_bodies; callers
	// fetch a selected message detail through GetMessage.
	if e.sqliteEngine != nil {
		return e.sqliteEngine.ListConversationMessages(
			ctx, convID, filter,
		)
	}
	if filter.SearchQuery != "" {
		// Full message bodies are deliberately absent from Parquet timeline
		// rows. Without the live SQLite FTS index there is no complete search
		// result to return.
		return nil, nil
	}

	release, err := e.AcquireQuerySlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return e.listConversationMessages(ctx, convID, filter)
}

// ListConversationMessagesSnapshot reads a live SQLite timeline in one
// ordered pass. A Parquet-only engine holds one committed cache generation
// while reading its page and revision.
func (e *DuckDBEngine) ListConversationMessagesSnapshot(
	ctx context.Context, convID int64, filter TextFilter,
) ([]MessageSummary, string, error) {
	if e.sqliteEngine != nil {
		return e.sqliteEngine.ListConversationMessagesSnapshot(ctx, convID, filter)
	}
	release, err := e.AcquireQuerySlot(ctx)
	if err != nil {
		return nil, "", err
	}
	defer release()
	revision, err := e.textCacheRevision()
	if err != nil {
		return nil, "", err
	}
	if filter.SearchQuery != "" {
		return nil, revision, nil
	}
	rows, err := e.listConversationMessages(ctx, convID, filter)
	return rows, revision, err
}

// listConversationMessages reads the Parquet fallback while its caller holds
// the DuckDB query slot and committed-cache read lock.
func (e *DuckDBEngine) listConversationMessages(
	ctx context.Context, convID int64, filter TextFilter,
) ([]MessageSummary, error) {
	where, args := e.buildTextFilterConditions(filter)
	where += " AND msg.conversation_id = ?"
	args = append(args, convID)

	limit := filter.Pagination.Limit
	if limit == 0 {
		limit = 500
	}

	direction := "ASC"
	if filter.SortDirection == SortDesc {
		direction = "DESC"
	}

	query := fmt.Sprintf(`
		WITH %s,
		filtered_msgs AS (
			SELECT msg.id
			FROM msg
			WHERE %s
			ORDER BY msg.sent_at %s, msg.id %s
			LIMIT ? OFFSET ?
		),
		msg_sender AS (
			SELECT mr.message_id,
				FIRST(p.email_address) AS from_email,
				FIRST(`+parquetviews.RecipientNameExpr("mr", "p")+`) AS from_name,
				FIRST(COALESCE(p.phone_number, '')) AS from_phone
			FROM mr
			JOIN p ON p.id = mr.participant_id
			WHERE mr.recipient_type = 'from'
			  AND mr.message_id IN (SELECT id FROM filtered_msgs)
			GROUP BY mr.message_id
		),
		direct_sender AS (
			SELECT msg.id AS message_id,
				COALESCE(p.email_address, '') AS from_email,
				`+parquetviews.DirectSenderNameExpr()+` AS from_name,
				COALESCE(p.phone_number, '') AS from_phone
			FROM msg
			JOIN filtered_msgs fm ON fm.id = msg.id
			JOIN p ON p.id = msg.sender_id
			WHERE msg.sender_id IS NOT NULL
			  AND msg.id NOT IN (SELECT message_id FROM msg_sender)
		)
		SELECT
			msg.id,
			COALESCE(msg.source_message_id, '') AS source_message_id,
			COALESCE(msg.conversation_id, 0) AS conversation_id,
			COALESCE(c.source_conversation_id, '') AS source_conversation_id,
			COALESCE(msg.subject, '') AS subject,
			COALESCE(msg.snippet, '') AS snippet,
			COALESCE(ms.from_email, ds.from_email, '') AS from_email,
			COALESCE(ms.from_name, ds.from_name, '') AS from_name,
			COALESCE(ms.from_phone, ds.from_phone, '') AS from_phone,
			msg.sent_at,
			COALESCE(msg.size_estimate, 0) AS size_estimate,
			COALESCE(msg.has_attachments, false) AS has_attachments,
			msg.hidden_text_present,
			COALESCE(msg.attachment_count, 0) AS attachment_count,
			msg.deleted_from_source_at,
			COALESCE(msg.message_type, '') AS message_type,
			COALESCE(c.title, '') AS conv_title
		FROM msg
		JOIN filtered_msgs fm ON fm.id = msg.id
		LEFT JOIN msg_sender ms ON ms.message_id = msg.id
		LEFT JOIN direct_sender ds ON ds.message_id = msg.id
		LEFT JOIN conv c ON c.id = msg.conversation_id
		ORDER BY msg.sent_at %s, msg.id %s
	`, e.archivalParquetCTEs(), where, direction, direction, direction, direction)

	args = append(args, limit, filter.Pagination.Offset)

	rows, err := e.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list conversation messages: %w", err)
	}
	defer func() { _ = rows.Close() }()

	return scanMessageSummaries(rows)
}

// TextSearch performs plain full-text search over text messages via FTS5.
// Returns empty results if SQLite is not available.
//
// Known limitation: results contain snippets but not full BodyText, so the
// chat timeline will show truncated previews for search results rather than
// the complete message body.
func (e *DuckDBEngine) TextSearch(
	ctx context.Context, query string, sourceID *int64, limit, offset int,
) ([]MessageSummary, error) {
	if e.sqliteDB == nil {
		return nil, nil
	}
	match := sanitizeTextSearchMatch(query)
	if match == "" {
		return nil, nil
	}
	return sqliteFTSTextSearch(ctx, e.sqliteDB, match, sourceID, limit, offset)
}

// GetTextStats returns aggregate stats for text messages.
func (e *DuckDBEngine) GetTextStats(
	ctx context.Context, opts TextStatsOptions,
) (*TotalStats, error) {
	release, err := e.AcquireQuerySlot(ctx)
	if err != nil {
		if e.useLiveSQL(err) {
			return e.sqliteEngine.GetTextStats(ctx, opts)
		}
		return nil, err
	}
	defer release()

	stats := &TotalStats{}

	filter := opts.Drill.Filter()
	filter.SourceID = opts.SourceID
	where, args := e.buildTextFilterConditions(filter)
	conditions := []string{where, store.LiveMessagesWhere("msg", false)}
	if opts.SearchQuery != "" {
		termPattern := "%" + escapeILIKE(opts.SearchQuery) + "%"
		conditions = append(conditions,
			"("+foldedLike("msg.subject")+" OR "+foldedLike("msg.snippet")+")")
		args = append(args, termPattern, termPattern)
	}

	whereClause := strings.Join(conditions, " AND ")

	msgQuery := fmt.Sprintf(`
		WITH %s
		SELECT
			COUNT(*) AS message_count,
			COALESCE(SUM(CASE WHEN msg.deleted_from_source_at IS NULL THEN 1 ELSE 0 END), 0) AS active_count,
			COALESCE(SUM(CASE WHEN msg.deleted_from_source_at IS NOT NULL THEN 1 ELSE 0 END), 0) AS source_deleted_count,
			COALESCE(SUM(CAST(msg.size_estimate AS BIGINT)), 0) AS total_size,
			CAST(COALESCE(SUM(att.attachment_count), 0) AS BIGINT) AS attachment_count,
			CAST(COALESCE(SUM(att.attachment_size), 0) AS BIGINT) AS attachment_size,
			COUNT(DISTINCT msg.source_id) AS account_count
		FROM msg
		LEFT JOIN att ON att.message_id = msg.id
		WHERE %s
	`, e.parquetCTEs(), whereClause)

	var attachmentSize sql.NullFloat64
	err = e.db.QueryRowContext(ctx, msgQuery, args...).Scan(
		&stats.MessageCount,
		&stats.ActiveMessageCount,
		&stats.SourceDeletedMessageCount,
		&stats.TotalSize,
		&stats.AttachmentCount,
		&attachmentSize,
		&stats.AccountCount,
	)
	if err != nil {
		return nil, fmt.Errorf("text stats query: %w", err)
	}
	if attachmentSize.Valid {
		stats.AttachmentSize = int64(attachmentSize.Float64)
	}

	// Label count for text messages.
	labelQuery := fmt.Sprintf(`
		WITH %s
		SELECT COUNT(DISTINCT LOWER(lbl.name))
		FROM msg
		JOIN ml ON ml.message_id = msg.id
		JOIN lbl ON lbl.id = ml.label_id
		WHERE %s
	`, e.parquetCTEs(), whereClause)

	if err := e.db.QueryRowContext(ctx, labelQuery, args...).Scan(
		&stats.LabelCount,
	); err != nil {
		stats.LabelCount = 0
	}

	return stats, nil
}

// scanMessageSummaries scans rows into MessageSummary slices.
// Shared by TextSearch and Parquet-based timeline fallback.
func scanMessageSummaries(rows *sql.Rows) ([]MessageSummary, error) {
	var results []MessageSummary
	for rows.Next() {
		var msg MessageSummary
		var sentAt sql.NullTime
		var deletedAt sql.NullTime
		if err := rows.Scan(
			&msg.ID,
			&msg.SourceMessageID,
			&msg.ConversationID,
			&msg.SourceConversationID,
			&msg.Subject,
			&msg.Snippet,
			&msg.FromEmail,
			&msg.FromName,
			&msg.FromPhone,
			&sentAt,
			&msg.SizeEstimate,
			&msg.HasAttachments,
			&msg.HiddenTextPresent,
			&msg.AttachmentCount,
			&deletedAt,
			&msg.MessageType,
			&msg.ConversationTitle,
		); err != nil {
			return nil, fmt.Errorf("scan message: %w", err)
		}
		if sentAt.Valid {
			msg.SentAt = sentAt.Time
		}
		if deletedAt.Valid {
			msg.DeletedAt = &deletedAt.Time
		}
		results = append(results, msg)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate messages: %w", err)
	}
	return results, nil
}
