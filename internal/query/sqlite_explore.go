package query

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
	"uuid"

	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store"
	"golang.org/x/sync/semaphore"
)

type sqliteExploreReader struct {
	path   string
	slot   *semaphore.Weighted
	store  *store.Store
	conn   *sql.Conn
	nonce  string
	closed bool
}

type liveExploreSnapshotKey struct{}
type liveExploreSnapshot struct {
	engine   *LiveExploreEngine
	revision string
}

// LiveExploreEngine serves entry listings during or after an automatic full rebuild.
// The archive pool is borrowed; the separate Explore reader is owned.
type LiveExploreEngine struct {
	*SQLiteEngine

	exploreReader *sqliteExploreReader
}

func NewLiveExploreEngine(db *sql.DB, archivePath string) *LiveExploreEngine {
	return &LiveExploreEngine{
		SQLiteEngine:  NewSQLiteEngine(db),
		exploreReader: &sqliteExploreReader{path: archivePath, slot: semaphore.NewWeighted(1)},
	}
}

// BeginExploreSnapshot binds identity, search, and listing reads to one revision.
// release ends the snapshot and lets the next request use the owned connection.
func (e *LiveExploreEngine) BeginExploreSnapshot(ctx context.Context) (context.Context, func(), string, error) {
	r := e.exploreReader
	if r == nil {
		return ctx, nil, "", &CacheUnavailableError{Readiness: CacheAbsent}
	}
	if err := r.slot.Acquire(ctx, 1); err != nil {
		return ctx, nil, "", fmt.Errorf("acquire live Explore reader: %w", err)
	}
	fail := func(err error) (context.Context, func(), string, error) { r.slot.Release(1); return ctx, nil, "", err }
	if r.closed {
		return fail(sql.ErrConnDone)
	}
	if r.store == nil {
		reader, err := store.OpenReadOnlyContext(ctx, r.path)
		if err != nil {
			return fail(err)
		}
		r.store = reader
	}
	if r.conn != nil {
		if err := r.conn.PingContext(ctx); err != nil {
			_ = r.conn.Close()
			r.conn = nil
		}
	}
	if r.conn == nil {
		conn, err := r.store.DB().Conn(ctx)
		if err != nil {
			return fail(err)
		}
		r.conn, r.nonce = conn, uuid.New().String()
	}
	ftsReady, hasFTSReadiness := e.currentFTSSearchReady()
	tx, err := r.conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	// Cancellation can discard the previous transaction's connection after
	// Ping returns. A replacement needs a fresh nonce before it serves rows.
	if errors.Is(err, sql.ErrConnDone) || errors.Is(err, driver.ErrBadConn) {
		_ = r.conn.Close()
		r.conn, err = r.store.DB().Conn(ctx)
		if err == nil {
			r.nonce = uuid.New().String()
			ftsReady, hasFTSReadiness = e.currentFTSSearchReady()
			tx, err = r.conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		}
	}
	if err != nil {
		return fail(err)
	}
	var version int64
	if err := tx.QueryRowContext(ctx, "PRAGMA data_version").Scan(&version); err != nil {
		_ = tx.Rollback()
		return fail(err)
	}
	revision := fmt.Sprintf("live-%s-%d", r.nonce, version)
	if hasFTSReadiness {
		ctx = store.WithReadSnapshotFTSSearchReadyContext(ctx, e.db, tx, ftsReady)
	} else {
		ctx = store.WithReadSnapshotContext(ctx, e.db, tx)
	}
	ctx = context.WithValue(ctx, liveExploreSnapshotKey{}, liveExploreSnapshot{e, revision})
	var once sync.Once
	release := func() { once.Do(func() { _ = tx.Rollback(); r.slot.Release(1) }) }
	return ctx, release, revision, nil
}

// ArchiveEmpty reports whether the archive holds no messages at all, as
// opposed to a request whose filters match none of them.
func (e *LiveExploreEngine) ArchiveEmpty(ctx context.Context) (bool, error) {
	var exists bool
	if err := e.queryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM messages)").Scan(&exists); err != nil {
		return false, fmt.Errorf("check for archived messages: %w", err)
	}
	return !exists, nil
}

// Explore lists current archive rows while auto mode has no analytical cache.
func (e *LiveExploreEngine) Explore(ctx context.Context, request ExploreRequest) (*ExploreResponse, error) {
	if len(request.Context.ParticipantIDs) > 0 || len(request.Context.AdditionalParticipantGroups) > 0 ||
		request.SentOnly || request.PersonInteractionsOnly || request.Search.Mode == SearchSemantic || request.Search.Mode == SearchHybrid {
		return nil, &CacheUnavailableError{Readiness: CacheAbsent}
	}
	provenance, err := validateExploreRequest(request)
	if err != nil {
		return nil, err
	}
	snapshot, ok := ctx.Value(liveExploreSnapshotKey{}).(liveExploreSnapshot)
	if !ok || snapshot.engine != e {
		var release func()
		ctx, release, snapshot.revision, err = e.BeginExploreSnapshot(ctx)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	conditions, args := buildExploreConditionsWithDialect(request, exploreConditionDialect{
		unicodeLower:   e.dialect.UnicodeLowerExpression,
		envelopeColumn: "email_address",
		dateComparison: func(column, operator string) string {
			return sqliteutil.TimestampKeyFunction + "(" + column + ") " + operator + " ?"
		},
		dateParam:    func(value time.Time) any { return sqliteutil.TimestampKey(value) },
		messageTypes: sqliteMessageTypeCondition,
		candidates: func(ids []int64) (string, []any) {
			encoded, _ := json.Marshal(ids)
			return "message_id IN (SELECT value FROM json_each(?))", []any{string(encoded)}
		},
	})
	conditions = "NOT internally_deleted AND occurred_at IS NOT NULL AND (" + conditions + ")"
	// Live reads see every archive row, so they apply the Full-room policy the
	// cache build applies to its message dataset.
	full := `(m.conversation_id IN (SELECT id FROM full_conversations) OR (m.conversation_id IS NULL AND ` + store.FullMessageWhere("m") + `))`
	fullConversations := `WITH full_conversations AS MATERIALIZED (
 SELECT allowed_conversation.id FROM conversations allowed_conversation WHERE ` + store.FullConversationWhere("allowed_conversation") + `
), `
	entryCore := buildScalarAnalyticalEntriesCTEWithSource("entry_core", false, "s.identifier", "NOT ("+archiveOnlyDeletionTargetGuard+")", full)
	// Projecting every message's provider state costs a pass over the whole
	// archive, so count and paging use it only when a filter reads it, and the
	// page hydration below projects just its own messages.
	mailboxState := noMailboxStateSQL
	if len(request.Context.InboxStates) > 0 || len(request.Context.ReadStates) > 0 {
		mailboxState = store.MailboxStateSelectSQL("")
	}
	core := fullConversations + "mailbox_state AS (" + mailboxState + "), " + entryCore
	chat := sqlIsChatPredicate("message_type", "conversation_type")
	response := &ExploreResponse{Rows: make([]EntryRow, 0), CacheRevision: snapshot.revision, SearchProvenance: provenance}
	limit := request.Page.Limit
	if limit == 0 {
		limit = defaultExploreLimit
	}
	// Count the grouped keys used for the page instead of scanning the archive
	// separately. A page past the end still needs the count query below.
	order := sqliteutil.TimestampKeyFunction + "(occurred_at)"
	grouped := core + `, entry_classified AS NOT MATERIALIZED (
  SELECT CASE WHEN ` + chat + ` THEN ` + sqlConversationEntryKeyExpr("") + ` ELSE ` + sqlMessageEntryKeyExpr("") + ` END AS entry_key,
   CASE WHEN ` + chat + ` THEN 'conversation' ELSE ` + identityindex.EntryKindSQL("message_type") + ` END AS entry_kind,
   CASE WHEN ` + chat + ` THEN NULL ELSE message_id END AS anchor_id,
   conversation_id, source_id, ` + order + ` AS order_at
  FROM entry_core AS analytical_entries WHERE (` + conditions + `)
 ), entry_keys AS (
  SELECT entry_key, entry_kind, anchor_id, conversation_id, source_id, MAX(order_at) AS order_at
  FROM entry_classified GROUP BY entry_key, entry_kind, anchor_id, conversation_id, source_id
 )`
	countSQL := grouped + ` SELECT COUNT(*) FROM entry_keys`
	keysSQL := grouped + ` SELECT entry_key, entry_kind, anchor_id, conversation_id, COUNT(*) OVER () FROM entry_keys
 ORDER BY order_at DESC, source_id ASC, entry_key ASC LIMIT ? OFFSET ?`
	keyArgs := append(append([]any{}, args...), limit, request.Page.Offset)
	rows, err := e.queryContext(ctx, keysSQL, keyArgs...)
	if err != nil {
		return nil, fmt.Errorf("page live entries: %w", err)
	}
	var pageKeys []liveExplorePageKey
	var values []string
	var pageKeyArgs, anchors []any
	for rows.Next() {
		var item liveExplorePageKey
		if err := rows.Scan(&item.entryKey, &item.entryKind, &item.anchorID, &item.conversationID, &response.TotalCount); err != nil {
			_ = rows.Close()
			return nil, err
		}
		item.position = len(pageKeys) + 1
		pageKeys = append(pageKeys, item)
		values = append(values, "(?, ?, ?, ?, ?)")
		pageKeyArgs = append(pageKeyArgs, item.entryKey, item.entryKind, item.anchorID, item.conversationID, item.position)
		if item.anchorID.Valid {
			anchors = append(anchors, item.anchorID.Int64)
		}
	}
	err = errors.Join(rows.Err(), rows.Close())
	if err != nil {
		return nil, err
	}
	if len(pageKeys) == 0 {
		if err := e.queryRowContext(ctx, countSQL, args...).Scan(&response.TotalCount); err != nil {
			return nil, fmt.Errorf("count live entries: %w", err)
		}
		return response, nil
	}
	// Run member rollup, participant links, and page row hydration as separate
	// queries inside the same read snapshot so SQLite does not re-expand
	// entry_core across a deep CTE DAG and trip SQLITE_LIMIT_EXPR_DEPTH.
	memberArgs := make([]any, 0, len(pageKeyArgs)+2*len(args))
	memberArgs = append(memberArgs, pageKeyArgs...)
	memberArgs = append(memberArgs, args...)
	memberArgs = append(memberArgs, args...)
	stats, err := e.loadLiveExploreStats(ctx, core, conditions, chat, values, memberArgs)
	if err != nil {
		return nil, fmt.Errorf("hydrate live entries: %w", err)
	}
	// Conversation page keys have no anchor until the member rollup selects one.
	for i, item := range pageKeys {
		if st, ok := stats[item.entryKey]; ok {
			memberArgs[i*5+2] = st.anchorID
		}
	}
	participants, err := e.loadLiveExploreParticipants(ctx, core, conditions, chat, values, memberArgs)
	if err != nil {
		return nil, fmt.Errorf("hydrate live entries: %w", err)
	}
	hydratedValues := make([]string, 0, len(pageKeys))
	hydratedArgs := make([]any, 0, len(pageKeys)*4+len(anchors)+1)
	for _, item := range pageKeys {
		st, ok := stats[item.entryKey]
		if !ok {
			continue
		}
		hydratedValues = append(hydratedValues, "(?, ?, ?, ?)")
		hydratedArgs = append(hydratedArgs, item.entryKey, item.entryKind, st.anchorID, item.position)
	}
	if len(hydratedValues) == 0 {
		return response, nil
	}
	// Only conversation rows lack an anchor, and they have no provider state.
	pageMailboxState := noMailboxStateSQL
	if len(anchors) > 0 {
		pageMailboxState = "SELECT * FROM (" + store.MailboxStateSelectSQL("") + ") state WHERE message_id IN (" +
			strings.TrimSuffix(strings.Repeat("?,", len(anchors)), ",") + ")"
		hydratedArgs = append(hydratedArgs, anchors...)
	}
	hydratedArgs = append(hydratedArgs, response.TotalCount)
	rows, err = e.queryContext(ctx, buildSQLiteExplorePageSQL(pageMailboxState, hydratedValues), hydratedArgs...)
	if err != nil {
		return nil, fmt.Errorf("hydrate live entries: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if err := scanExploreRows(rows, response); err != nil {
		return nil, err
	}
	for i := range response.Rows {
		row := &response.Rows[i]
		if st, ok := stats[row.Key]; ok {
			row.MessageCount = st.messageCount
			row.HasAttachments = st.hasAttachments
			row.AttachmentCount = st.attachmentCount
			row.AttachmentSize = st.attachmentSize
			row.DeletedFromSource = st.deletedFromSource
		}
		if p, ok := participants[row.Key]; ok {
			row.ParticipantIDs = p.ids
			row.ParticipantLabels = p.labels
			row.CounterpartParticipantID = p.counterpartID
			row.CounterpartLabel = p.counterpartLabel
		}
	}
	return response, nil
}

type liveExplorePageKey struct {
	entryKey       string
	entryKind      string
	anchorID       sql.NullInt64
	conversationID sql.NullInt64
	position       int
}

type liveExploreEntryStats struct {
	anchorID          int64
	messageCount      int64
	hasAttachments    bool
	deletedFromSource bool
	attachmentCount   int64
	attachmentSize    int64
}

type liveExploreEntryParticipants struct {
	ids              []int64
	labels           []string
	counterpartID    *int64
	counterpartLabel string
}

func buildSQLiteExploreMembersCTE(core, conditions, chat, selectCols string, values []string, materialized bool) string {
	hint := "NOT MATERIALIZED"
	if materialized {
		hint = "MATERIALIZED"
	}
	return core + `, page_keys(entry_key, entry_kind, anchor_id, page_conversation_id, position) AS MATERIALIZED (
 VALUES ` + strings.Join(values, ",") + `
 ), members AS ` + hint + ` (
 SELECT ` + selectCols + ` FROM page_keys p JOIN entry_core AS analytical_entries ON analytical_entries.message_id = p.anchor_id
 WHERE p.entry_kind <> 'conversation' AND (` + conditions + `)
 UNION ALL
 SELECT ` + selectCols + ` FROM page_keys p JOIN entry_core AS analytical_entries ON analytical_entries.conversation_id = p.page_conversation_id
 WHERE p.entry_kind = 'conversation' AND (` + conditions + `) AND (` + chat + `)
 )`
}

func (e *LiveExploreEngine) loadLiveExploreStats(
	ctx context.Context,
	core, conditions, chat string,
	values []string,
	args []any,
) (map[string]liveExploreEntryStats, error) {
	const selectCols = `p.entry_key, analytical_entries.message_id, analytical_entries.occurred_at,
  analytical_entries.has_attachments, analytical_entries.deleted_from_source,
  (SELECT COUNT(*) FROM attachments a WHERE a.message_id = analytical_entries.message_id) AS attachment_count,
  (SELECT COALESCE(SUM(a.size), 0) FROM attachments a WHERE a.message_id = analytical_entries.message_id) AS attachment_size`
	query := buildSQLiteExploreMembersCTE(core, conditions, chat, selectCols, values, false) + `
 SELECT entry_key, message_id, message_count, has_attachments, deleted_from_source, attachment_count, attachment_size
 FROM (
  SELECT m.entry_key, m.message_id,
   ROW_NUMBER() OVER (PARTITION BY m.entry_key ORDER BY ` + sqliteutil.TimestampKeyFunction + `(m.occurred_at) DESC, m.message_id DESC) AS rn,
   COUNT(*) OVER (PARTITION BY m.entry_key) AS message_count,
   MAX(m.has_attachments) OVER (PARTITION BY m.entry_key) AS has_attachments,
   MAX(m.deleted_from_source) OVER (PARTITION BY m.entry_key) AS deleted_from_source,
   COALESCE(SUM(m.attachment_count) OVER (PARTITION BY m.entry_key), 0) AS attachment_count,
   COALESCE(SUM(m.attachment_size) OVER (PARTITION BY m.entry_key), 0) AS attachment_size
  FROM members m
 ) WHERE rn = 1`
	rows, err := e.queryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	stats := make(map[string]liveExploreEntryStats, len(values))
	for rows.Next() {
		var key string
		var st liveExploreEntryStats
		if err := rows.Scan(
			&key, &st.anchorID, &st.messageCount, &st.hasAttachments,
			&st.deletedFromSource, &st.attachmentCount, &st.attachmentSize,
		); err != nil {
			return nil, err
		}
		stats[key] = st
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	return stats, nil
}

func (e *LiveExploreEngine) loadLiveExploreParticipants(
	ctx context.Context,
	core, conditions, chat string,
	values []string,
	args []any,
) (map[string]*liveExploreEntryParticipants, error) {
	const selectCols = `p.entry_key, analytical_entries.message_id, analytical_entries.sender_id`
	query := strings.Replace(buildSQLiteExploreMembersCTE(core, conditions, chat, selectCols, values, true), "WITH ", "WITH RECURSIVE ", 1) + `, links AS (
  SELECT m.entry_key, mr.participant_id FROM members m JOIN message_recipients mr ON mr.message_id = m.message_id
  UNION
  SELECT entry_key, sender_id FROM members WHERE sender_id IS NOT NULL
  UNION
  SELECT p.entry_key, cp.participant_id FROM page_keys p JOIN conversation_participants cp ON cp.conversation_id = p.page_conversation_id
  WHERE p.entry_kind = 'conversation'
 ), owners(id) AS (
  SELECT p.id FROM account_identities ai JOIN participants p
    ON p.email_address IS NOT NULL AND TRIM(p.email_address) <> '' AND LOWER(p.email_address) = LOWER(ai.address)
  UNION
  SELECT pi.participant_id FROM account_identities ai JOIN participant_identifiers pi
    ON (pi.identifier_type = 'email' AND LOWER(pi.identifier_value) = LOWER(ai.address)
        AND NOT EXISTS (SELECT 1 FROM participants p WHERE p.id = pi.participant_id AND p.email_address IS NOT NULL AND TRIM(p.email_address) <> ''))
    OR (pi.identifier_type <> 'email' AND pi.identifier_value = ai.address)
 ), entry_owners(entry_key, id) AS (
  SELECT p.entry_key, owners.id FROM page_keys p CROSS JOIN owners
  UNION
  SELECT p.entry_key, CASE WHEN COALESCE(m.source_is_from_me, 0)
    THEN COALESCE(m.sender_id, matched.participant_id, single_sender.participant_id)
    ELSE COALESCE(matched.participant_id, m.sender_id, single_sender.participant_id) END
  FROM page_keys p JOIN messages m ON m.id = p.anchor_id
  LEFT JOIN (
    SELECT mr.message_id, MIN(mr.participant_id) AS participant_id
    FROM page_keys page_owner JOIN message_recipients mr ON mr.message_id = page_owner.anchor_id
    JOIN messages msg ON msg.id = mr.message_id
    JOIN account_identities ai ON ai.source_id = msg.source_id AND LOWER(ai.address) = LOWER(mr.email_address)
    WHERE mr.recipient_type = 'from' AND mr.email_address IS NOT NULL AND TRIM(mr.email_address) <> ''
    GROUP BY mr.message_id
  ) matched ON matched.message_id = m.id
  LEFT JOIN (
    SELECT mr.message_id, CASE WHEN COUNT(*) = 1 THEN MIN(mr.participant_id) END AS participant_id
    FROM page_keys page_owner JOIN message_recipients mr ON mr.message_id = page_owner.anchor_id
    WHERE mr.recipient_type = 'from' GROUP BY mr.message_id
  ) single_sender ON single_sender.message_id = m.id
  WHERE m.is_from_me AND COALESCE(m.sender_id, matched.participant_id, single_sender.participant_id) IS NOT NULL
 ), candidate_cluster(root, id) AS (
  SELECT participant_id, participant_id FROM links
  UNION
  SELECT id, id FROM entry_owners
  UNION
  SELECT c.root, CASE WHEN edge.participant_a = c.id THEN edge.participant_b ELSE edge.participant_a END
  FROM candidate_cluster c JOIN participant_links edge ON edge.participant_a = c.id OR edge.participant_b = c.id
 ), eligible_participants(id) AS (
  SELECT DISTINCT cc.root FROM candidate_cluster cc JOIN participants human ON human.id = cc.id
  WHERE LOWER(COALESCE(human.domain, '')) <> 'resource.calendar.google.com'
    AND LOWER(COALESCE(human.domain, '')) NOT LIKE '%.resource.calendar.google.com'
 ), owner_cluster(entry_key, id) AS (
  SELECT o.entry_key, o.id FROM entry_owners o JOIN eligible_participants eligible ON eligible.id = o.id
  UNION
  SELECT c.entry_key, CASE WHEN edge.participant_a = c.id THEN edge.participant_b ELSE edge.participant_a END
  FROM owner_cluster c JOIN participant_links edge ON edge.participant_a = c.id OR edge.participant_b = c.id
 )
 SELECT l.entry_key, l.participant_id, person.id IS NOT NULL,
  CASE WHEN person.id IS NOT NULL THEN ` + sqlAnalyticalEntriesParticipantLabel("person") + ` ELSE '' END,
  EXISTS (SELECT 1 FROM owner_cluster o WHERE o.entry_key = l.entry_key),
  EXISTS (SELECT 1 FROM owner_cluster o WHERE o.entry_key = l.entry_key AND o.id = l.participant_id),
  EXISTS (SELECT 1 FROM eligible_participants eligible WHERE eligible.id = l.participant_id)
 FROM links l
 LEFT JOIN participants person ON person.id = l.participant_id
 ORDER BY l.entry_key, l.participant_id`
	rows, err := e.queryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	participants := make(map[string]*liveExploreEntryParticipants, len(values))
	for rows.Next() {
		var key, label string
		var participantID int64
		var hasPerson, ownerKnown, isOwner, eligible bool
		if err := rows.Scan(&key, &participantID, &hasPerson, &label, &ownerKnown, &isOwner, &eligible); err != nil {
			return nil, err
		}
		entry := participants[key]
		if entry == nil {
			entry = &liveExploreEntryParticipants{
				ids:    make([]int64, 0),
				labels: make([]string, 0),
			}
			participants[key] = entry
		}
		entry.ids = append(entry.ids, participantID)
		if hasPerson {
			if !utf8.ValidString(label) {
				label = string([]rune(label))
			}
			entry.labels = append(entry.labels, label)
			if entry.counterpartID == nil && ownerKnown && !isOwner && eligible {
				entry.counterpartID = new(participantID)
				entry.counterpartLabel = label
			}
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	for _, entry := range participants {
		slices.Sort(entry.labels)
		entry.labels = slices.Compact(entry.labels)
	}
	return participants, nil
}

// noMailboxStateSQL is an empty mailbox_state relation.
const noMailboxStateSQL = "SELECT CAST(NULL AS INTEGER) AS message_id, CAST(NULL AS TEXT) AS inbox_state, CAST(NULL AS TEXT) AS read_state WHERE 0"

func buildSQLiteExplorePageSQL(pageMailboxState string, values []string) string {
	// SQLite's bare grouped columns select one sender row, like DuckDB FIRST.
	senders := strings.ReplaceAll(sqlPageSenderLabels("SELECT anchor_id FROM page"), "FIRST(", "(")
	return `WITH page(entry_key, entry_kind, anchor_id, position) AS MATERIALIZED (
 VALUES ` + strings.Join(values, ",") + `
 ), page_mailbox_state AS (` + pageMailboxState + `), page_senders AS (` + senders + `)
 SELECT p.entry_key, p.entry_kind, m.id, m.conversation_id, m.sent_at,
 m.source_id, COALESCE(s.source_type, ''), COALESCE(s.identifier, ''),
 COALESCE(m.message_type, ''), COALESCE(c.conversation_type, ''),
 CASE WHEN p.entry_kind = 'conversation' THEN COALESCE(NULLIF(c.title, ''), 'Conversation')
 ELSE COALESCE(NULLIF(m.subject, ''), NULLIF(c.title, ''), m.snippet, '') END,
 COALESCE(m.snippet, ''),
 '[]', '[]', NULL, 0, 0, 0, 0,
 COALESCE(mailbox.inbox_state, 'unknown'), COALESCE(mailbox.read_state, 'unknown'),
 0, ?, NULL, COALESCE(senders.sender_label, ''), ''
 FROM page p JOIN messages m ON m.id = p.anchor_id
 JOIN sources s ON s.id = m.source_id LEFT JOIN conversations c ON c.id = m.conversation_id
 LEFT JOIN page_senders senders ON senders.sender_message_id = p.anchor_id
 LEFT JOIN page_mailbox_state mailbox ON mailbox.message_id = p.anchor_id
 ORDER BY p.position`
}

// Close releases the owned reader after all requests have finished.
func (e *LiveExploreEngine) Close() error {
	if e.exploreReader == nil {
		return nil
	}
	r := e.exploreReader
	if err := r.slot.Acquire(context.Background(), 1); err != nil {
		return fmt.Errorf("close live Explore reader: %w", err)
	}
	defer r.slot.Release(1)
	r.closed = true
	var connErr, readerErr error
	if r.conn != nil {
		connErr = r.conn.Close()
		if errors.Is(connErr, sql.ErrConnDone) {
			connErr = nil
		}
		r.conn = nil
	}
	if r.store != nil {
		readerErr = r.store.Close()
		r.store = nil
	}
	return errors.Join(connErr, readerErr)
}
