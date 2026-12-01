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

	"go.kenn.io/msgvault/internal/calevent"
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
	tx, err := r.conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	// Cancellation can discard the previous transaction's connection after
	// Ping returns. A replacement needs a fresh nonce before it serves rows.
	if errors.Is(err, sql.ErrConnDone) || errors.Is(err, driver.ErrBadConn) {
		_ = r.conn.Close()
		r.conn, err = r.store.DB().Conn(ctx)
		if err == nil {
			r.nonce = uuid.New().String()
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
	ctx = store.WithReadSnapshotContext(ctx, e.db, tx)
	ctx = context.WithValue(ctx, liveExploreSnapshotKey{}, liveExploreSnapshot{e, revision})
	var once sync.Once
	release := func() { once.Do(func() { _ = tx.Rollback(); r.slot.Release(1) }) }
	return ctx, release, revision, nil
}

// Explore lists current archive rows while auto mode has no analytical cache.
func (e *LiveExploreEngine) Explore(ctx context.Context, request ExploreRequest) (*ExploreResponse, error) {
	if request.Search.Mode == SearchSemantic || request.Search.Mode == SearchHybrid {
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
	request.Context.ParticipantIDs, err = e.expandLiveParticipantClusters(ctx, request.Context.ParticipantIDs)
	if err != nil {
		return nil, err
	}
	groups := make([][]int64, len(request.Context.AdditionalParticipantGroups))
	for i, group := range request.Context.AdditionalParticipantGroups {
		groups[i], err = e.expandLiveParticipantClusters(ctx, group)
		if err != nil {
			return nil, err
		}
	}
	request.Context.AdditionalParticipantGroups = groups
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
	eventKind := identityindex.EntryKindSQL("m.message_type") + " IN ('event','meeting')"
	core := `WITH RECURSIVE full_conversations AS MATERIALIZED (
 SELECT allowed_conversation.id FROM conversations allowed_conversation WHERE ` + store.FullConversationWhere("allowed_conversation") + `
), relationship_activity_exclusions AS MATERIALIZED (
 SELECT m.id AS message_id FROM messages m JOIN sources src ON src.id=m.source_id
 WHERE (m.id IN (` + store.UnsentCandidateMessageIDsSQL() + `) AND ` + store.UnsentMessageSQL() + `)
 OR ` + calevent.EmailInviteSQL("m.message_type", "src.source_type", "EXISTS (SELECT 1 FROM source_merge_archive_only_messages marker WHERE marker.message_id=m.id)") + `
), source_owner_participants AS (
 SELECT ai.source_id, p.id FROM participants p JOIN account_identities ai ON msgvault_unicode_lower(p.email_address)=msgvault_unicode_lower(ai.address)
 WHERE p.email_address IS NOT NULL AND trim(p.email_address) <> ''
 UNION
 SELECT ai.source_id, pi.participant_id FROM participant_identifiers pi JOIN account_identities ai
 ON (pi.identifier_type='email' AND msgvault_unicode_lower(pi.identifier_value)=msgvault_unicode_lower(ai.address)
     AND NOT EXISTS (SELECT 1 FROM participants p WHERE p.id=pi.participant_id AND p.email_address IS NOT NULL AND trim(p.email_address)<>''))
 OR (pi.identifier_type<>'email' AND pi.identifier_value=ai.address)
), owner_participants AS (
 SELECT DISTINCT id FROM source_owner_participants
), message_attribution AS NOT MATERIALIZED (
 SELECT m.id AS message_id, m.sender_id, m.is_from_me, m.source_is_from_me,
  (SELECT MIN(mr.participant_id) FROM message_recipients mr JOIN account_identities ai ON ai.source_id=m.source_id AND msgvault_unicode_lower(ai.address)=msgvault_unicode_lower(mr.email_address) WHERE mr.message_id=m.id AND mr.recipient_type='from' AND mr.email_address IS NOT NULL AND trim(mr.email_address)<>'') AS envelope_owner,
  EXISTS (SELECT 1 FROM message_recipients mr WHERE mr.message_id=m.id AND mr.recipient_type='from' AND mr.email_address IS NOT NULL AND trim(mr.email_address)<>'') AS envelope_present,
  (SELECT CASE WHEN COUNT(DISTINCT mr.participant_id)=1 THEN MIN(mr.participant_id) END FROM message_recipients mr WHERE mr.message_id=m.id AND mr.recipient_type='from') AS single_from,
  EXISTS (SELECT 1 FROM source_owner_participants o WHERE o.source_id=m.source_id AND o.id=m.sender_id) AS sender_is_owner
 FROM messages m
), native_owner AS NOT MATERIALIZED (
 SELECT message_id, CASE WHEN source_is_from_me THEN COALESCE(sender_id,envelope_owner,single_from) ELSE COALESCE(envelope_owner,sender_id,single_from) END AS participant_id
 FROM message_attribution WHERE is_from_me OR envelope_owner IS NOT NULL OR (NOT envelope_present AND sender_is_owner)
), identity_walk(root,id) AS (
 SELECT id,id FROM owner_participants
 UNION SELECT w.root,l.participant_b FROM participant_links l JOIN identity_walk w ON w.id=l.participant_a
 UNION SELECT w.root,l.participant_a FROM participant_links l JOIN identity_walk w ON w.id=l.participant_b
), valid_owner_roots AS (
 SELECT DISTINCT w.root FROM identity_walk w JOIN participants p ON p.id=w.id
 WHERE lower(COALESCE(p.domain,'')) <> 'resource.calendar.google.com'
 AND lower(COALESCE(p.domain,'')) NOT LIKE '%.resource.calendar.google.com'
), owner_cluster AS (
 SELECT w.id FROM identity_walk w JOIN owner_participants o ON o.id=w.root JOIN valid_owner_roots v ON v.root=w.root
), event_owner_walk(root,id) AS (
 SELECT n.participant_id,n.participant_id FROM native_owner n JOIN messages m ON m.id=n.message_id WHERE n.participant_id IS NOT NULL AND ` + eventKind + `
 UNION SELECT w.root,l.participant_b FROM participant_links l JOIN event_owner_walk w ON w.id=l.participant_a
 UNION SELECT w.root,l.participant_a FROM participant_links l JOIN event_owner_walk w ON w.id=l.participant_b
), valid_event_owners AS (
 SELECT DISTINCT w.root FROM event_owner_walk w JOIN participants p ON p.id=w.id
 WHERE lower(COALESCE(p.domain,'')) <> 'resource.calendar.google.com'
 AND lower(COALESCE(p.domain,'')) NOT LIKE '%.resource.calendar.google.com'
), relationship_owner_event_messages AS MATERIALIZED (
 SELECT m.id AS message_id FROM messages m
 WHERE ` + eventKind + ` AND (m.sender_id IN (SELECT id FROM owner_cluster)
 OR EXISTS (SELECT 1 FROM message_recipients mr WHERE mr.message_id=m.id AND mr.participant_id IN (SELECT id FROM owner_cluster))
 OR EXISTS (SELECT 1 FROM native_owner n JOIN valid_event_owners v ON v.root=n.participant_id WHERE n.message_id=m.id))
), ` + buildScalarAnalyticalEntriesCTEWithSource("entry_core", false, "s.identifier", "NOT ("+archiveOnlyDeletionTargetGuard+")", full)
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
	keysSQL := grouped + ` SELECT entry_key, entry_kind, anchor_id, conversation_id, source_id, COUNT(*) OVER () FROM entry_keys
 ORDER BY order_at DESC, source_id ASC, entry_key ASC LIMIT ? OFFSET ?`
	keyArgs := append(append([]any{}, args...), limit, request.Page.Offset)
	rows, err := e.queryContext(ctx, keysSQL, keyArgs...)
	if err != nil {
		return nil, fmt.Errorf("page live entries: %w", err)
	}
	var values []string
	var pageArgs []any
	for rows.Next() {
		var key, kind string
		var anchor, conversation sql.NullInt64
		var sourceID int64
		if err := rows.Scan(&key, &kind, &anchor, &conversation, &sourceID, &response.TotalCount); err != nil {
			_ = rows.Close()
			return nil, err
		}
		values = append(values, "(?, ?, ?, ?, ?, ?)")
		pageArgs = append(pageArgs, key, kind, anchor, conversation, sourceID, len(values))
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
	rows, err = e.queryContext(ctx, buildSQLiteExplorePageSQL(core, conditions, chat, values), pageArgs...)
	if err != nil {
		return nil, fmt.Errorf("hydrate live entries: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if err := scanExploreRows(rows, response); err != nil {
		return nil, err
	}
	return response, nil
}

func (e *LiveExploreEngine) expandLiveParticipantClusters(ctx context.Context, ids []int64) ([]int64, error) {
	if len(ids) == 0 {
		return ids, nil
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, fmt.Errorf("encode participant filters: %w", err)
	}
	rows, err := e.queryContext(ctx, `WITH RECURSIVE members(id) AS (
 SELECT value FROM json_each(?)
 UNION SELECT l.participant_b FROM participant_links l JOIN members m ON m.id=l.participant_a
 UNION SELECT l.participant_a FROM participant_links l JOIN members m ON m.id=l.participant_b
) SELECT id FROM members ORDER BY id`, string(encoded))
	if err != nil {
		return nil, fmt.Errorf("expand participant filters: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var expanded []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan participant filter: %w", err)
		}
		expanded = append(expanded, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate participant filters: %w", err)
	}
	return expanded, nil
}

func buildSQLiteExplorePageSQL(core, conditions, chat string, values []string) string {
	// SQLite's bare grouped columns select one sender row, like DuckDB FIRST.
	senders := strings.ReplaceAll(sqlPageSenderLabels("SELECT anchor_id FROM page WHERE entry_kind <> 'conversation'"), "FIRST(", "(")
	return core + `, page_keys(entry_key, entry_kind, anchor_id, page_conversation_id, page_source_id, position) AS MATERIALIZED (
 VALUES ` + strings.Join(values, ",") + `
 ), members AS MATERIALIZED (
 SELECT p.entry_key, analytical_entries.* FROM page_keys p JOIN entry_core AS analytical_entries ON analytical_entries.message_id = p.anchor_id
 WHERE p.entry_kind <> 'conversation' AND (` + conditions + `)
 UNION ALL
 SELECT p.entry_key, analytical_entries.* FROM page_keys p JOIN entry_core AS analytical_entries ON analytical_entries.conversation_id = p.page_conversation_id AND analytical_entries.source_id = p.page_source_id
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
 ), candidate_walk(root,id) AS (
 SELECT participant_id,participant_id FROM links
 UNION SELECT w.root,l.participant_b FROM participant_links l JOIN candidate_walk w ON w.id=l.participant_a
 UNION SELECT w.root,l.participant_a FROM participant_links l JOIN candidate_walk w ON w.id=l.participant_b
 ), valid_candidates AS (
 SELECT DISTINCT w.root FROM candidate_walk w JOIN participants person ON person.id=w.id
 WHERE lower(COALESCE(person.domain,'')) <> 'resource.calendar.google.com'
 AND lower(COALESCE(person.domain,'')) NOT LIKE '%.resource.calendar.google.com'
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
 stats.deleted_from_source, ?,
 CASE WHEN EXISTS (SELECT 1 FROM owner_participants) OR EXISTS (SELECT 1 FROM native_owner n JOIN valid_candidates v ON v.root=n.participant_id WHERE n.message_id=m.id)
 THEN (SELECT MIN(l.participant_id) FROM links l WHERE l.entry_key=p.entry_key
  AND l.participant_id IN (SELECT root FROM valid_candidates)
  AND l.participant_id NOT IN (SELECT id FROM owner_cluster)
  AND NOT EXISTS (SELECT 1 FROM native_owner n JOIN candidate_walk w ON w.root=n.participant_id AND w.id=l.participant_id JOIN valid_candidates v ON v.root=n.participant_id WHERE n.message_id=m.id)) END,
 CASE WHEN p.entry_kind = 'conversation' THEN '' ELSE COALESCE(senders.sender_label, '') END
 FROM page p JOIN messages m ON m.id = p.anchor_id
 JOIN sources s ON s.id = m.source_id LEFT JOIN conversations c ON c.id = m.conversation_id
 JOIN stats ON stats.entry_key = p.entry_key
 LEFT JOIN page_senders senders ON senders.sender_message_id = p.anchor_id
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
