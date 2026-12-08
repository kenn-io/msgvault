package query

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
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
		candidates: func(ids []int64) (string, any) {
			encoded, _ := json.Marshal(ids)
			return "message_id IN (SELECT value FROM json_each(?))", string(encoded)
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
 ORDER BY ` + exploreEntryOrder(request, "", "order_at") + ` LIMIT ? OFFSET ?`
	keyArgs := append(append([]any{}, args...), limit, request.Page.Offset)
	rows, err := e.queryContext(ctx, keysSQL, keyArgs...)
	if err != nil {
		return nil, fmt.Errorf("page live entries: %w", err)
	}
	var values []string
	var pageArgs, anchors []any
	for rows.Next() {
		var key, kind string
		var anchor, conversation sql.NullInt64
		if err := rows.Scan(&key, &kind, &anchor, &conversation, &response.TotalCount); err != nil {
			_ = rows.Close()
			return nil, err
		}
		values = append(values, "(?, ?, ?, ?, ?)")
		pageArgs = append(pageArgs, key, kind, anchor, conversation, len(values))
		if anchor.Valid {
			anchors = append(anchors, anchor.Int64)
		}
	}
	err = errors.Join(rows.Err(), rows.Close())
	if err != nil {
		return nil, err
	}
	if len(values) == 0 {
		if err := e.queryRowContext(ctx, countSQL, args...).Scan(&response.TotalCount); err != nil {
			return nil, fmt.Errorf("count live entries: %w", err)
		}
		return response, nil
	}
	pageArgs = append(pageArgs, args...)
	pageArgs = append(pageArgs, args...)
	pageArgs = append(pageArgs, response.TotalCount)
	// Only conversation rows lack an anchor, and they have no provider state.
	pageMailboxState := noMailboxStateSQL
	if len(anchors) > 0 {
		pageMailboxState = "SELECT * FROM (" + store.MailboxStateSelectSQL("") + ") state WHERE message_id IN (" +
			strings.TrimSuffix(strings.Repeat("?,", len(anchors)), ",") + ")"
		pageArgs = append(anchors, pageArgs...)
	}
	pageCore := fullConversations + "mailbox_state AS (" + pageMailboxState + "), " + entryCore
	rows, err = e.queryContext(ctx, buildSQLiteExplorePageSQL(pageCore, conditions, chat, values), pageArgs...)
	if err != nil {
		return nil, fmt.Errorf("hydrate live entries: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if err := scanExploreRows(rows, response); err != nil {
		return nil, err
	}
	return response, nil
}

// noMailboxStateSQL is an empty mailbox_state relation.
const noMailboxStateSQL = "SELECT CAST(NULL AS INTEGER) AS message_id, CAST(NULL AS TEXT) AS inbox_state, CAST(NULL AS TEXT) AS read_state WHERE 0"

func buildSQLiteExplorePageSQL(core, conditions, chat string, values []string) string {
	// SQLite's bare grouped columns select one sender row, like DuckDB FIRST.
	senders := strings.ReplaceAll(sqlPageSenderLabels("SELECT anchor_id FROM page WHERE entry_kind <> 'conversation'"), "FIRST(", "(")
	return core + `, page_keys(entry_key, entry_kind, anchor_id, page_conversation_id, position) AS MATERIALIZED (
 VALUES ` + strings.Join(values, ",") + `
 ), members AS MATERIALIZED (
 SELECT p.entry_key, analytical_entries.* FROM page_keys p JOIN entry_core AS analytical_entries ON analytical_entries.message_id = p.anchor_id
 WHERE p.entry_kind <> 'conversation' AND (` + conditions + `)
 UNION ALL
 SELECT p.entry_key, analytical_entries.* FROM page_keys p JOIN entry_core AS analytical_entries ON analytical_entries.conversation_id = p.page_conversation_id
 WHERE p.entry_kind = 'conversation' AND (` + conditions + `) AND (` + chat + `)
 ), stats AS (
 SELECT entry_key, COUNT(*) AS message_count, MAX(has_attachments) AS has_attachments,
 MAX(deleted_from_source) AS deleted_from_source FROM members GROUP BY entry_key
 ), page AS MATERIALIZED (
 SELECT p.entry_key, p.entry_kind, p.position,
 (SELECT message_id FROM members m WHERE m.entry_key = p.entry_key
  ORDER BY ` + sqliteutil.TimestampKeyFunction + `(occurred_at) DESC, message_id DESC LIMIT 1) AS anchor_id
 FROM page_keys p
 ), links AS (
 SELECT m.entry_key, mr.participant_id FROM members m JOIN message_recipients mr ON mr.message_id = m.message_id
 UNION
 SELECT entry_key, sender_id FROM members WHERE sender_id IS NOT NULL
 UNION
 SELECT p.entry_key, cp.participant_id FROM page_keys p JOIN conversation_participants cp ON cp.conversation_id = p.page_conversation_id
 WHERE p.entry_kind = 'conversation'
 ), page_senders AS (` + senders + `)
 SELECT p.entry_key, p.entry_kind, m.id, m.conversation_id, m.sent_at,
 m.source_id, COALESCE(s.source_type, ''), COALESCE(s.identifier, ''),
 COALESCE(m.message_type, ''), COALESCE(c.conversation_type, ''),
 CASE WHEN p.entry_kind = 'conversation' THEN COALESCE(NULLIF(c.title, ''), 'Conversation')
 ELSE COALESCE(NULLIF(m.subject, ''), NULLIF(c.title, ''), m.snippet, '') END,
 COALESCE(m.snippet, ''),
 (SELECT json_group_array(participant_id) FROM (SELECT participant_id FROM links WHERE entry_key = p.entry_key ORDER BY participant_id)),
 (SELECT json_group_array(label) FROM (SELECT ` + sqlAnalyticalEntriesParticipantLabel("person") + ` AS label
 FROM participants person WHERE person.id IN (SELECT participant_id FROM links WHERE entry_key = p.entry_key) GROUP BY label ORDER BY label)),
 NULL, stats.message_count, stats.has_attachments,
 (SELECT COUNT(*) FROM attachments a WHERE a.message_id IN (SELECT message_id FROM members WHERE entry_key = p.entry_key)),
 (SELECT COALESCE(SUM(size), 0) FROM attachments a WHERE a.message_id IN (SELECT message_id FROM members WHERE entry_key = p.entry_key)),
 COALESCE(mailbox.inbox_state, 'unknown'), COALESCE(mailbox.read_state, 'unknown'),
 stats.deleted_from_source, ?, NULL, CASE WHEN p.entry_kind = 'conversation' THEN '' ELSE COALESCE(senders.sender_label, '') END
 FROM page p JOIN messages m ON m.id = p.anchor_id
 JOIN sources s ON s.id = m.source_id LEFT JOIN conversations c ON c.id = m.conversation_id
 JOIN stats ON stats.entry_key = p.entry_key
 LEFT JOIN page_senders senders ON senders.sender_message_id = p.anchor_id
 LEFT JOIN mailbox_state mailbox ON mailbox.message_id = p.anchor_id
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
