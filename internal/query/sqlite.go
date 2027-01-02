package query

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query/bodycontext"
	"go.kenn.io/msgvault/internal/query/parquetviews"
	"go.kenn.io/msgvault/internal/query/querydialect"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/docbank/ledger"
)

// SQLiteEngine implements Engine using direct SQL queries.
// Despite its name, it is dialect-agnostic and supports both SQLite
// (default) and PostgreSQL via the dialect field.
type SQLiteEngine struct {
	db      *sql.DB
	dialect querydialect.Dialect

	// FTS availability cache - thread-safe with mutex.
	// Only caches successful checks; errors cause retries on next call.
	ftsMu          sync.Mutex
	ftsResult      bool
	ftsChecked     bool
	ftsSearchReady func() bool

	metadataFTSMu     sync.Mutex
	metadataFTSProbed bool

	senderMessageBoundOverride   int // test-only override for senderMessageBound when > 0
	senderCandidateLimitOverride int // test-only override for senderCandidateLimit when > 0
	searchWalkWindowOverride     int // test-only override for searchWalkWindow when > 0
}

// ArchiveOnlyDeletionTargetGuard checks the portable marker that survives
// subsets without full merge provenance.
const ArchiveOnlyDeletionTargetGuard = `NOT EXISTS (
	SELECT 1 FROM source_merge_archive_only_messages marker
	WHERE marker.message_id = m.id
)`

// NewSQLiteEngine creates a new SQLite-backed query engine.
func NewSQLiteEngine(db *sql.DB) *SQLiteEngine {
	return &SQLiteEngine{db: db, dialect: querydialect.SQLite{}}
}

// NewEngineWithDialect creates a query engine with an explicit dialect.
// Use this to construct a PostgreSQL-backed engine:
//
//	engine := query.NewEngineWithDialect(db, querydialect.PostgreSQL{})
func NewEngineWithDialect(db *sql.DB, d querydialect.Dialect) *SQLiteEngine {
	return &SQLiteEngine{db: db, dialect: d}
}

// SetFTSSearchReady configures an optional store-backed readiness check for FTS
// search queries. While fn returns false (for example during deferred FTS
// backfill), hasFTSTable returns false without caching it so search uses the
// subject/snippet fallback and switches to FTS5 as soon as backfill completes.
func (e *SQLiteEngine) SetFTSSearchReady(fn func() bool) {
	e.ftsMu.Lock()
	defer e.ftsMu.Unlock()
	e.ftsSearchReady = fn
}

func (e *SQLiteEngine) CurrentFTSSearchReady() (bool, bool) {
	e.ftsMu.Lock()
	fn := e.ftsSearchReady
	e.ftsMu.Unlock()
	if fn == nil {
		return false, false
	}
	return fn(), true
}

// hasFTSTable checks if the FTS index is available for this dialect.
// Result is cached after first successful check. Errors cause retries on next call.
// Thread-safe via mutex.
func (e *SQLiteEngine) hasFTSTable(ctx context.Context) bool {
	if ready, ok := store.FTSSearchReadyFromSnapshot(ctx, e.db); ok && !ready {
		return false
	}

	e.ftsMu.Lock()
	defer e.ftsMu.Unlock()

	if e.ftsSearchReady != nil && !e.ftsSearchReady() {
		return false
	}

	// Fast path: already successfully checked
	if e.ftsChecked {
		return e.ftsResult
	}

	// The dialect's HasFTSTableSQL() probe is the existence check for BOTH
	// backends: SQLite checks sqlite_master for the messages_fts virtual
	// table; PostgreSQL checks information_schema for the messages.search_fts
	// column. We must NOT run a hardcoded SQLite-only `SELECT 1 FROM
	// messages_fts` secondary probe unconditionally — on PostgreSQL there is
	// no messages_fts relation (PG uses an inline search_fts TSVECTOR column),
	// so that probe errors with `relation "messages_fts" does not exist`
	// (42P01), causing FTS to be cached as unavailable and PG Search to
	// silently fall back to subject/snippet LIKE instead of the tsvector
	// ranking path.
	var count int
	err := e.QueryRowContext(ctx, e.dialect.HasFTSTableSQL()).Scan(&count)
	if err != nil {
		// On error (canceled context, temporary DB issue), return false
		// but don't cache so next call can retry.
		return false
	}
	if count == 0 {
		e.ftsResult = false
		e.ftsChecked = true
		return false
	}

	// Dialect-aware liveness probe. SQLite's existence check (sqlite_master)
	// does NOT prove the fts5 module is loadable: a DB built by an
	// fts5-enabled binary still lists messages_fts in sqlite_master when
	// opened by a no-fts5 binary, but querying it fails with
	// `no such module: fts5`. Run the dialect's liveness SQL to confirm the
	// table is actually queryable, mirroring store.SQLiteDialect.FTSAvailable.
	// PostgreSQL returns "" here (its column probe is authoritative).
	if liveness := e.dialect.FTSLivenessSQL(); liveness != "" {
		var probe int
		lerr := e.QueryRowContext(ctx, liveness).Scan(&probe)
		// sql.ErrNoRows means the table is queryable but empty — still
		// available. Any other error (e.g. no such module) means FTS is
		// not usable: cache false so search uses the LIKE fallback.
		if lerr != nil && !errors.Is(lerr, sql.ErrNoRows) {
			e.ftsResult = false
			e.ftsChecked = true
			return false
		}
	}

	e.ftsResult = true
	e.ftsChecked = true
	return e.ftsResult
}

// Close is a no-op for SQLiteEngine since it doesn't own the connection.
func (e *SQLiteEngine) Close() error {
	return nil
}

// QueryContext runs QueryContext with dialect-aware placeholder rebinding.
func (e *SQLiteEngine) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return store.ReadDBContext(ctx, e.db).QueryContext(ctx, e.dialect.Rebind(query), args...)
}

// QueryRowContext runs QueryRowContext with dialect-aware placeholder rebinding.
func (e *SQLiteEngine) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return store.ReadDBContext(ctx, e.db).QueryRowContext(ctx, e.dialect.Rebind(query), args...)
}

// escapeSQLiteLike escapes LIKE wildcard characters (%, _, \) with \.
func escapeSQLiteLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// aggDimension describes the variable parts of an aggregate query for a given ViewType.
type aggDimension struct {
	groupByMessage bool
	keyExpr        string // SQL expression returned as the grouping key
	groupExpr      string // SQL expression used to group key-equivalent rows
	joins          string // JOIN clauses for the dimension table(s)
	whereExpr      string // additional WHERE condition (e.g., key IS NOT NULL)
}

// eligibleParticipantNameExpr applies conversation-policy eligibility to
// every fallback stored on a shared participant row. A currently Full message
// may share its participant with a Cold room whose roster supplied the name.
func eligibleParticipantNameExpr(alias string) string {
	displayName := `CASE WHEN ` + store.FullParticipantNameWhere(alias+`.id`, alias+`.display_name`) +
		` THEN NULLIF(TRIM(` + alias + `.display_name), '') END`
	phone := `CASE WHEN ` + store.FullParticipantValueWhere(alias+`.id`, `'phone'`, alias+`.phone_number`) +
		` THEN NULLIF(` + alias + `.phone_number, '') END`
	email := `CASE WHEN ` + store.FullParticipantValueWhere(alias+`.id`, `'email'`, alias+`.email_address`) +
		` THEN NULLIF(` + alias + `.email_address, '') END`
	// A service ID is a display fallback, never an observed name.
	return `COALESCE(` + displayName + `, ` + phone + `, ` + email + `, ` + identityindex.ParticipantIdentifierExpr(alias, "") + `, '')`
}

// eligibleSenderAddressSQL admits a From row whose sender address may be
// used: a relayed author's envelope address, or an eligible participant email.
func eligibleSenderAddressSQL(mrAlias, participantAlias string) string {
	return `((` + mrAlias + `.is_relayed AND COALESCE(` + mrAlias + `.email_address, '') <> '') OR ` +
		store.FullParticipantValueWhere(participantAlias+`.id`, `'email'`, participantAlias+`.email_address`) + `)`
}

// eligibleSenderEmailExpr prefers a relayed author's envelope address, as
// identityindex.RelayAddressSubquery does, and otherwise an eligible email.
func eligibleSenderEmailExpr(alias string) string {
	return `COALESCE(` + identityindex.RelayAddressSubquery("m.id", "message_recipients") + `, NULLIF(` + eligibleParticipantEmailExpr(alias) + `, ''), '')`
}

// eligibleRecipientNameExpr keeps per-message names first while checking the
// participant fallback fields against their own current evidence.
// It follows recipientNameExpr's order: a relayed author's envelope address
// precedes the participant's email, and a numeric X ID is the last label.
func eligibleRecipientNameExpr(mrAlias, participantAlias string) string {
	messageName := `CASE WHEN ` + store.FullParticipantNameWhere(participantAlias+`.id`, mrAlias+`.display_name`) +
		` THEN NULLIF(TRIM(` + mrAlias + `.display_name), '') END`
	displayName := `CASE WHEN ` + store.FullParticipantNameWhere(participantAlias+`.id`, participantAlias+`.display_name`) +
		` THEN NULLIF(TRIM(` + participantAlias + `.display_name), '') END`
	phone := `CASE WHEN ` + store.FullParticipantValueWhere(participantAlias+`.id`, `'phone'`, participantAlias+`.phone_number`) +
		` THEN NULLIF(` + participantAlias + `.phone_number, '') END`
	relayed := `CASE WHEN ` + mrAlias + `.is_relayed THEN NULLIF(` + mrAlias + `.email_address, '') END`
	email := `CASE WHEN ` + store.FullParticipantValueWhere(participantAlias+`.id`, `'email'`, participantAlias+`.email_address`) +
		` THEN NULLIF(` + participantAlias + `.email_address, '') END`
	return `COALESCE(` + messageName + `, ` + displayName + `, ` + phone + `, ` + relayed + `, ` + email + `, ` + identityindex.ParticipantIdentifierExpr(participantAlias, "") + `, '')`
}

func eligibleParticipantAddressMatchSQL(alias string) string {
	return `((` + alias + `.email_address = ? AND ` + store.FullParticipantValueWhere(alias+`.id`, `'email'`, alias+`.email_address`) + `) OR (` +
		alias + `.phone_number = ? AND ` + store.FullParticipantValueWhere(alias+`.id`, `'phone'`, alias+`.phone_number`) + `))`
}

func eligibleParticipantHasAddressSQL(alias string) string {
	return `((` + alias + `.email_address IS NOT NULL AND ` + alias + `.email_address != '' AND ` +
		store.FullParticipantValueWhere(alias+`.id`, `'email'`, alias+`.email_address`) + `) OR (` +
		alias + `.phone_number IS NOT NULL AND ` + alias + `.phone_number != '' AND ` +
		store.FullParticipantValueWhere(alias+`.id`, `'phone'`, alias+`.phone_number`) + `))`
}

func eligibleParticipantEmailExpr(alias string) string {
	return `CASE WHEN ` + store.FullParticipantValueWhere(alias+`.id`, `'email'`, alias+`.email_address`) +
		` THEN COALESCE(` + alias + `.email_address, '') ELSE '' END`
}

func eligibleParticipantPhoneExpr(alias string) string {
	return `CASE WHEN ` + store.FullParticipantValueWhere(alias+`.id`, `'phone'`, alias+`.phone_number`) +
		` THEN COALESCE(` + alias + `.phone_number, '') ELSE '' END`
}

func rawSenderEmailExpr(alias string) string {
	return `COALESCE(` + identityindex.RelayAddressSubquery("m.id", "message_recipients") + `, NULLIF(` + alias + `.email_address, ''), '')`
}

func rawRecipientNameExpr(mrAlias, participantAlias string) string {
	relayed := `CASE WHEN ` + mrAlias + `.is_relayed THEN NULLIF(` + mrAlias + `.email_address, '') END`
	return `COALESCE(NULLIF(TRIM(` + mrAlias + `.display_name), ''), NULLIF(TRIM(` + participantAlias + `.display_name), ''), NULLIF(` + participantAlias + `.phone_number, ''), ` + relayed + `, NULLIF(` + participantAlias + `.email_address, ''), ` + identityindex.ParticipantIdentifierExpr(participantAlias, "") + `, '')`
}

func rawParticipantEmailExpr(alias string) string {
	return `COALESCE(` + alias + `.email_address, '')`
}

func rawParticipantNameExpr(alias string) string {
	return `COALESCE(NULLIF(TRIM(` + alias + `.display_name), ''), NULLIF(` + alias + `.phone_number, ''), NULLIF(` + alias + `.email_address, ''), ` + identityindex.ParticipantIdentifierExpr(alias, "") + `, '')`
}

func rawParticipantPhoneExpr(alias string) string {
	return `COALESCE(` + alias + `.phone_number, '')`
}

func senderEligibilityFor(includeCold bool) search.SenderEligibility {
	if includeCold {
		return nil
	}
	return store.SenderEligibility
}

// aggDimensionForView returns the SQL dimension definition for a given ViewType.
func aggDimensionForView(d querydialect.Dialect, view ViewType, timeGranularity TimeGranularity) (aggDimension, error) {
	switch view {
	case ViewSenders:
		return aggDimension{
			keyExpr: identityindex.SenderAddressExpr("mr", "p"),
			joins: `JOIN message_recipients mr ON mr.message_id = m.id AND mr.recipient_type = 'from'
				JOIN participants p ON p.id = mr.participant_id`,
			whereExpr: identityindex.SenderAddressExpr("mr", "p") + " IS NOT NULL AND " + eligibleSenderAddressSQL("mr", "p"),
		}, nil
	case ViewSenderNames:
		nameExpr := eligibleRecipientNameExpr("mr", "p")
		return aggDimension{
			keyExpr: nameExpr,
			joins: `JOIN message_recipients mr ON mr.message_id = m.id AND mr.recipient_type = 'from'
				JOIN participants p ON p.id = mr.participant_id`,
			whereExpr: nameExpr + " != ''",
		}, nil
	case ViewRecipients:
		return aggDimension{
			keyExpr: "p.email_address",
			joins: `JOIN message_recipients mr ON mr.message_id = m.id AND mr.recipient_type IN ('to', 'cc', 'bcc')
				JOIN participants p ON p.id = mr.participant_id`,
			// One participant can hold several To/Cc/Bcc rows on a message;
			// keep only its first row so the message counts once.
			whereExpr: "p.email_address IS NOT NULL AND " + store.FullParticipantValueWhere("p.id", "'email'", "p.email_address") +
				` AND NOT EXISTS (SELECT 1 FROM message_recipients mr_dup
					WHERE mr_dup.message_id = mr.message_id AND mr_dup.participant_id = mr.participant_id
						AND mr_dup.recipient_type IN ('to', 'cc', 'bcc') AND mr_dup.id < mr.id)`,
		}, nil
	case ViewRecipientNames:
		nameExpr := eligibleRecipientNameExpr("mr", "p")
		return aggDimension{
			keyExpr: nameExpr,
			joins: `JOIN message_recipients mr ON mr.message_id = m.id AND mr.recipient_type IN ('to', 'cc', 'bcc')
				JOIN participants p ON p.id = mr.participant_id`,
			whereExpr:      nameExpr + " != ''",
			groupByMessage: true,
		}, nil
	case ViewDomains:
		return aggDimension{
			keyExpr: identityindex.SenderDomainExpr("mr", "p"),
			joins: `JOIN message_recipients mr ON mr.message_id = m.id AND mr.recipient_type = 'from'
				JOIN participants p ON p.id = mr.participant_id`,
			whereExpr: identityindex.SenderDomainExpr("mr", "p") + " != '' AND " + eligibleSenderAddressSQL("mr", "p"),
		}, nil
	case ViewLabels:
		return aggDimension{
			keyExpr:   "MIN(l.name)",
			groupExpr: d.UnicodeLowerExpression("l.name"),
			joins: `JOIN message_labels ml ON ml.message_id = m.id
				JOIN labels l ON l.id = ml.label_id`,
			whereExpr: `NOT EXISTS (
				SELECT 1 FROM message_labels earlier
				JOIN labels other ON other.id = earlier.label_id
				WHERE earlier.message_id = ml.message_id
				  AND earlier.label_id < ml.label_id
				  AND ` + d.UnicodeLowerExpression("other.name") + " = " + d.UnicodeLowerExpression("l.name") + `
			)`,
		}, nil
	case ViewLists:
		return aggDimension{
			// List-Id drills compare case-insensitively. Group by that same
			// equivalence relation, while MIN retains one unmodified stored
			// spelling as the stable representative key.
			keyExpr:   "MIN(m.list_id)",
			groupExpr: d.UnicodeLowerExpression("COALESCE(m.list_id, '')"),
			whereExpr: "m.list_id IS NOT NULL AND m.list_id != ''",
		}, nil
	case ViewTime:
		var gran string
		switch timeGranularity {
		case TimeYear:
			gran = "year"
		case TimeMonth:
			gran = querydialect.TimeGranularityMonth
		case TimeDay:
			gran = querydialect.TimeGranularityDay
		default:
			return aggDimension{}, fmt.Errorf("unsupported time granularity: %d", timeGranularity)
		}
		return aggDimension{
			keyExpr:   d.TimeTruncExpression("m.sent_at", gran),
			joins:     "",
			whereExpr: "m.sent_at IS NOT NULL",
		}, nil
	default:
		return aggDimension{}, fmt.Errorf("unsupported view type: %v", view)
	}
}

// aggregateBaselineConditions apply to every view, so they do not count as a
// request filter. Room policy is always on and matches most of an archive.
var aggregateBaselineConditions = map[string]struct{}{
	store.LiveMessagesWhere("m", false): {},
	store.LiveMessagesWhere("m", true):  {},
	store.FullMessageWhere("m"):         {},
	emailOnlyFilterM:                    {},
	textMsgTypeFilter():                 {},
}

// buildAggregateSQL builds a complete aggregate query from a dimension and filter parts.
func buildAggregateSQL(dim aggDimension, filterJoins string, filterConditions []string, sort string) string {
	allJoins := dim.joins
	if filterJoins != "" {
		allJoins += "\n" + filterJoins
	}

	from := "messages m"
	allWhere := strings.Join(filterConditions, " AND ")
	if dim.groupByMessage {
		from, allJoins, dim.keyExpr, allWhere = recipientNameMessages(
			from, "m", dim.keyExpr, allJoins, allWhere)
	} else if dim.whereExpr != "" {
		allWhere += " AND " + dim.whereExpr
	}

	narrowed := false
	for _, condition := range filterConditions {
		if _, baseline := aggregateBaselineConditions[condition]; !baseline {
			narrowed = true
			break
		}
	}
	attachmentSize := "COALESCE(SUM(att.att_size), 0)"
	attachmentCount := "COALESCE(SUM(att.att_count), 0)"
	if narrowed {
		attachmentSize = "COALESCE(SUM((SELECT SUM(a.size) FROM attachments a WHERE a.message_id = m.id)), 0)"
		attachmentCount = "COALESCE(SUM((SELECT COUNT(*) FROM attachments a WHERE a.message_id = m.id)), 0)"
	} else {
		allJoins += `
			LEFT JOIN (
				SELECT message_id, SUM(size) as att_size, COUNT(*) as att_count
				FROM attachments
				GROUP BY message_id
			) att ON att.message_id = m.id`
	}

	groupExpr := dim.keyExpr
	if dim.groupExpr != "" {
		groupExpr = dim.groupExpr
	}

	// The outer derived table needs an explicit alias — PostgreSQL
	// rejects subqueries in FROM without one ("syntax error at or near
	// ')'"); SQLite tolerates either form, so `AS agg` is portable.
	return fmt.Sprintf(`
		SELECT key, count, total_size, attachment_size, attachment_count, total_unique
		FROM (
			SELECT
				%s as key,
				COUNT(*) as count,
				COALESCE(SUM(m.size_estimate), 0) as total_size,
				%s as attachment_size,
				%s as attachment_count,
				COUNT(*) OVER() as total_unique
			FROM %s
			%s
			WHERE %s
		GROUP BY %s
	) AS agg
		%s
		LIMIT ?
	`, dim.keyExpr, attachmentSize, attachmentCount, from, allJoins, allWhere, groupExpr, sort)
}

// optsToFilterConditions converts AggregateOptions into WHERE conditions and args.
func optsToFilterConditions(d querydialect.Dialect, opts AggregateOptions, prefix string) ([]string, []any) {
	var conditions []string
	var args []any

	// Always exclude rows soft-deleted by deduplicate; gate
	// source-deleted on opts.HideDeletedFromSource via the helper.
	conditions = append(conditions, store.LiveMessagesWhere(strings.TrimSuffix(prefix, "."), opts.HideDeletedFromSource), store.FullMessageWhere(strings.TrimSuffix(prefix, ".")))

	conditions, args = appendSourceFilter(
		conditions, args, prefix, opts.SourceID, opts.SourceIDs,
	)
	conditions, args = appendAccountScopeConditions(conditions, args, opts.AccountScopes, strings.TrimSuffix(prefix, "."))
	// Normalize absolute instants through the active backend dialect.
	if opts.After != nil {
		conditions = append(conditions, d.DateComparison(prefix+"sent_at", ">="))
		args = append(args, d.DateParam(*opts.After))
	}
	if opts.Before != nil {
		conditions = append(conditions, d.DateComparison(prefix+"sent_at", "<"))
		args = append(args, d.DateParam(*opts.Before))
	}
	if opts.WithAttachmentsOnly {
		conditions = append(conditions, d.BoolTrueExpr(prefix+"has_attachments"))
	}

	return conditions, args
}

// sortClause returns ORDER BY clause for aggregates.
// Always includes a secondary sort by key to ensure deterministic ordering when
// primary sort values are equal (e.g., two labels with the same count).
// Returns an error if the SortField is not a valid enum value.
func sortClause(opts AggregateOptions) (string, error) {
	var field string
	switch opts.SortField {
	case SortByCount:
		field = SortFieldCount
	case SortBySize:
		field = "total_size"
	case SortByAttachmentSize:
		field = "attachment_size"
	case SortByName:
		field = SortFieldKey
	default:
		return "", fmt.Errorf("unsupported sort field: %d", opts.SortField)
	}

	dir := "DESC"
	if opts.SortDirection == SortAsc {
		dir = "ASC"
	}

	// Secondary sort by key ensures deterministic ordering for ties
	if field == SortFieldKey {
		return fmt.Sprintf("ORDER BY %s %s", field, dir), nil
	}
	return fmt.Sprintf("ORDER BY %s %s, key ASC", field, dir), nil
}

// buildFilterJoinsAndConditions builds JOIN and WHERE clauses from a MessageFilter.
// Returns joinClauses (already joined by \n), conditions (slice), and args.
// This is used for SubAggregate to apply drill-down filters before sub-grouping.
func (e *SQLiteEngine) buildFilterJoinsAndConditions(filter MessageFilter) (string, []string, []any) {
	predicate, args := senderMatchSQL(filter, 0)
	return e.buildFilterWithSender(filter, "m.source_id", predicate, args)
}

func (e *SQLiteEngine) buildFilterWithSender(filter MessageFilter, sourceColumn string, senderPredicate string, senderArgs []any) (string, []string, []any) {
	// Structured filters use membership or correlated subqueries, so this
	// builder emits no JOIN of its own. The empty join slot is preserved because callers
	// (SubAggregate) concatenate the search-side FTS join onto it.
	var conditions []string
	var args []any

	const prefix = "m."

	// Include all messages (deleted messages shown with indicator in TUI)

	// Always exclude rows soft-deleted by deduplicate; gate
	// source-deleted on filter.HideDeletedFromSource via the helper.
	conditions = append(conditions,
		store.LiveMessagesWhere("m", filter.HideDeletedFromSource),
		store.LexicalMessageWhere("m", filter.includeCold),
	)

	conditions, args = appendIDFilter(
		conditions, args, sourceColumn, filter.SourceID, filter.SourceIDs,
	)
	conditions, args = appendAccountScopeConditions(conditions, args, filter.AccountScopes, "m")

	if filter.ConversationID != nil {
		conditions = append(conditions, prefix+"conversation_id = ?")
		args = append(args, *filter.ConversationID)
	}

	if filter.After != nil {
		conditions = append(conditions, e.dialect.DateComparison(prefix+"sent_at", ">="))
		args = append(args, e.dialect.DateParam(*filter.After))
	}

	if filter.Before != nil {
		conditions = append(conditions, e.dialect.DateComparison(prefix+"sent_at", "<"))
		args = append(args, e.dialect.DateParam(*filter.Before))
	}

	if filter.WithAttachmentsOnly {
		conditions = append(conditions, e.dialect.BoolTrueExpr(prefix+"has_attachments"))
	}

	if filter.MessageType != "" {
		condition, conditionArgs := SQLiteMessageTypeCondition("m", []string{filter.MessageType})
		if condition != "" {
			conditions = append(conditions, condition)
			args = append(args, conditionArgs...)
		}
	}
	conditions, args = appendExactListIDCondition(e.dialect, conditions, args, prefix+"list_id", filter.ListID)
	// Address and name must match the same from-row or direct sender.
	if filter.Sender != "" {
		conditions = append(conditions, senderPredicate)
		args = append(args, senderArgs...)
	} else {
		if filter.MatchesEmpty(ViewSenders) {
			// A message has an "empty sender" only if it has no from-recipient with a
			// non-empty email/phone AND no direct sender_id. NOT EXISTS keeps the
			// predicate message-scoped (no per-from-row multiplication).
			conditions = append(conditions, `(NOT EXISTS (
			SELECT 1 FROM message_recipients mr_filter_from
			JOIN participants p_filter_from ON p_filter_from.id = mr_filter_from.participant_id
			WHERE mr_filter_from.message_id = m.id
			  AND mr_filter_from.recipient_type = 'from'
			  AND `+eligibleParticipantHasAddressSQL("p_filter_from")+`
		) AND m.sender_id IS NULL)`)
		}

		// Sender name filter — check both message_recipients (email) and direct sender_id (WhatsApp/chat).
		// Uses EXISTS so a message with multiple 'from' rows sharing the queried
		// display name is not multiplied into duplicate result rows.
		if filter.SenderName != "" {
			conditions = append(conditions, fmt.Sprintf(`(EXISTS (
			SELECT 1 FROM message_recipients mr_filter_from
			JOIN participants p_filter_from ON p_filter_from.id = mr_filter_from.participant_id
			WHERE mr_filter_from.message_id = m.id
			  AND mr_filter_from.recipient_type = 'from'
			  AND %s = ?
		) OR EXISTS (
			SELECT 1 FROM participants p_direct_sender
			WHERE p_direct_sender.id = m.sender_id
			  AND %s = ?
			))`, eligibleRecipientNameExpr("mr_filter_from", "p_filter_from"), eligibleParticipantNameExpr("p_direct_sender")))
			args = append(args, filter.SenderName, filter.SenderName)
		}
	}

	if filter.SenderName == "" && filter.MatchesEmpty(ViewSenderNames) {
		// A message has an "empty sender name" only if it has no from-recipient name AND no direct sender_id with a name.
		conditions = append(conditions, fmt.Sprintf(`(NOT EXISTS (
			SELECT 1 FROM message_recipients mr_sn
			JOIN participants p_sn ON p_sn.id = mr_sn.participant_id
			WHERE mr_sn.message_id = m.id
			  AND mr_sn.recipient_type = 'from'
			  AND %s != ''
		) AND NOT EXISTS (
			SELECT 1 FROM participants p_ds
			WHERE p_ds.id = m.sender_id
			  AND %s != ''
		))`, eligibleRecipientNameExpr("mr_sn", "p_sn"), eligibleParticipantNameExpr("p_ds")))
	}

	// Recipient + recipient-name filters — use EXISTS to avoid 1:N join
	// multiplication.
	//
	// When BOTH the email and the display name are filtered, they must match
	// the SAME to/cc/bcc row, not two independent EXISTS that a
	// multi-recipient message could satisfy via different rows. So fold them
	// into a single correlated EXISTS when both are set; otherwise keep the
	// per-field EXISTS.
	if filter.Recipient != "" && filter.RecipientName != "" {
		conditions = append(conditions, fmt.Sprintf(`EXISTS (
			SELECT 1 FROM message_recipients mr_filter_to
			JOIN participants p_filter_to ON p_filter_to.id = mr_filter_to.participant_id
			WHERE mr_filter_to.message_id = m.id
			  AND mr_filter_to.recipient_type IN ('to', 'cc', 'bcc')
			  AND %s
			  AND %s = ?
		)`, eligibleParticipantAddressMatchSQL("p_filter_to"), eligibleRecipientNameExpr("mr_filter_to", "p_filter_to")))
		args = append(args, filter.Recipient, filter.Recipient, filter.RecipientName)
	} else if filter.Recipient != "" {
		conditions = append(conditions, `EXISTS (
			SELECT 1 FROM message_recipients mr_filter_to
			JOIN participants p_filter_to ON p_filter_to.id = mr_filter_to.participant_id
			WHERE mr_filter_to.message_id = m.id
			  AND mr_filter_to.recipient_type IN ('to', 'cc', 'bcc')
			  AND `+eligibleParticipantAddressMatchSQL("p_filter_to")+`
		)`)
		args = append(args, filter.Recipient, filter.Recipient)
	} else if filter.MatchesEmpty(ViewRecipients) {
		conditions = append(conditions, `NOT EXISTS (
			SELECT 1 FROM message_recipients mr_filter_to
			WHERE mr_filter_to.message_id = m.id
			  AND mr_filter_to.recipient_type IN ('to', 'cc', 'bcc')
		)`)
	}

	// Recipient name filter — use EXISTS to avoid 1:N join multiplication.
	// When the recipient email is also set, the combined predicate above
	// already constrains the name to the same to/cc/bcc row.
	if filter.RecipientName != "" && filter.Recipient == "" {
		conditions = append(conditions, fmt.Sprintf(`EXISTS (
			SELECT 1 FROM message_recipients mr_filter_to
			JOIN participants p_filter_to ON p_filter_to.id = mr_filter_to.participant_id
			WHERE mr_filter_to.message_id = m.id
			  AND mr_filter_to.recipient_type IN ('to', 'cc', 'bcc')
			  AND %s = ?
		)`, eligibleRecipientNameExpr("mr_filter_to", "p_filter_to")))
		args = append(args, filter.RecipientName)
	} else if filter.RecipientName == "" && filter.MatchesEmpty(ViewRecipientNames) {
		conditions = append(conditions, fmt.Sprintf(`NOT EXISTS (
			SELECT 1 FROM message_recipients mr_rn
			JOIN participants p_rn ON p_rn.id = mr_rn.participant_id
			WHERE mr_rn.message_id = m.id
			  AND mr_rn.recipient_type IN ('to', 'cc', 'bcc')
			  AND %s != ''
		)`, eligibleRecipientNameExpr("mr_rn", "p_rn")))
	}

	// Domain filter — use EXISTS so a message with multiple 'from' rows sharing
	// the queried domain is not multiplied into duplicate result rows.
	if filter.Domain != "" {
		conditions = append(conditions, `EXISTS (
			SELECT 1 FROM message_recipients mr_filter_from
			JOIN participants p_filter_from ON p_filter_from.id = mr_filter_from.participant_id
			WHERE mr_filter_from.message_id = m.id
			  AND mr_filter_from.recipient_type = 'from'
			  AND LOWER(`+identityindex.SenderDomainExpr("mr_filter_from", "p_filter_from")+`) = ?
			  AND `+eligibleSenderAddressSQL("mr_filter_from", "p_filter_from")+`
		)`)
		args = append(args, strings.ToLower(filter.Domain))
	} else if filter.MatchesEmpty(ViewDomains) {
		// A message has an "empty domain" only if it has no from-recipient with a
		// non-empty domain. NOT EXISTS keeps the predicate message-scoped.
		conditions = append(conditions, `NOT EXISTS (
			SELECT 1 FROM message_recipients mr_filter_from
			JOIN participants p_filter_from ON p_filter_from.id = mr_filter_from.participant_id
			WHERE mr_filter_from.message_id = m.id
			  AND mr_filter_from.recipient_type = 'from'
			  AND `+identityindex.SenderDomainExpr("mr_filter_from", "p_filter_from")+` != ''
			  AND `+eligibleSenderAddressSQL("mr_filter_from", "p_filter_from")+`
		)`)
	}

	// Label filter — use EXISTS to avoid 1:N join multiplication.
	if filter.Label != "" {
		conditions = append(conditions, `EXISTS (
			SELECT 1 FROM message_labels ml_filter
			JOIN labels l_filter ON l_filter.id = ml_filter.label_id
			WHERE ml_filter.message_id = m.id
			  AND `+exactLabelCondition(e.dialect, "l_filter.name")+`
		)`)
		args = append(args, filter.Label)
	} else if filter.MatchesEmpty(ViewLabels) {
		conditions = append(conditions, "NOT EXISTS (SELECT 1 FROM message_labels ml WHERE ml.message_id = m.id)")
	}

	// Time period filter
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

		var gran string
		switch granularity {
		case TimeYear:
			gran = "year"
		case TimeMonth:
			gran = querydialect.TimeGranularityMonth
		case TimeDay:
			gran = querydialect.TimeGranularityDay
		default:
			gran = querydialect.TimeGranularityMonth
		}
		timeExpr := e.dialect.TimeTruncExpression(prefix+"sent_at", gran)
		conditions = append(conditions, timeExpr+" = ?")
		args = append(args, filter.TimeRange.Period)
	}

	return "", conditions, args
}

func exactLabelCondition(d querydialect.Dialect, column string) string {
	return d.UnicodeLowerExpression(column) + " = " + d.UnicodeLowerExpression("?")
}

// appendExactListIDCondition compares List-Ids literally and without case,
// using the backend's Unicode-aware fold on both operands.
func appendExactListIDCondition(
	d querydialect.Dialect, conditions []string, args []any, column, listID string,
) ([]string, []any) {
	if listID == "" {
		return conditions, args
	}
	value := d.UnicodeLowerExpression("COALESCE(" + column + ", '')")
	condition := value + " = " + d.UnicodeLowerExpression("?")
	return append(conditions, condition), append(args, listID)
}

// SubAggregate performs aggregation on a filtered subset of messages.
// This is used for sub-grouping after drill-down.
func (e *SQLiteEngine) SubAggregate(ctx context.Context, filter MessageFilter, groupBy ViewType, opts AggregateOptions) ([]AggregateRow, error) {
	if opts.SourceIDs != nil || opts.SourceID != nil {
		filter.SourceID = nil
		filter.SourceIDs = nil
	}
	// Reconcile opts.HideDeletedFromSource into filter so the helper
	// inside buildFilterJoinsAndConditions / optsToFilterConditions
	// sees the OR of both fields. Mirrors the DuckDB SubAggregate
	// path so both engines emit one authoritative live-message
	// predicate per query.
	if opts.HideDeletedFromSource {
		filter.HideDeletedFromSource = true
	}
	filterJoins, filterConditions, args := e.buildFilterJoinsAndConditions(filter)

	// Add opts-based conditions. Note: optsToFilterConditions emits
	// its own LiveMessagesWhere clause (correct for the Aggregate
	// caller below, which doesn't go through buildFilterJoinsAndConditions).
	// In SubAggregate this means both filter-side and opts-side helpers
	// emit the same clause, producing a redundant-but-correct AND chain.
	optsConds, optsArgs := optsToFilterConditions(e.dialect, opts, "m.")
	filterConditions = append(filterConditions, optsConds...)
	args = append(args, optsArgs...)
	if defaultsToEmail(search.ParseOR(opts.SearchQuery), &filter, opts.AccountScopes) {
		filterConditions = append(filterConditions, emailOnlyFilterM)
	}

	searchJoins, searchConds, searchArgs :=
		e.buildAggregateSearchParts(ctx, parseAnalyticsSearch(opts.SearchQuery, defaultsToEmail(nil, &filter, opts.AccountScopes)), groupBy, false)
	filterConditions = append(filterConditions, searchConds...)
	args = append(args, searchArgs...)
	if searchJoins != "" {
		filterJoins += "\n" + searchJoins
	}

	return e.executeAggregate(ctx, groupBy, opts, filterJoins, filterConditions, args)
}

// Aggregate performs grouping based on the provided ViewType.
func (e *SQLiteEngine) Aggregate(ctx context.Context, groupBy ViewType, opts AggregateOptions) ([]AggregateRow, error) {
	conditions, args := optsToFilterConditions(e.dialect, opts, "m.")
	if defaultsToEmail(search.ParseOR(opts.SearchQuery), nil, opts.AccountScopes) {
		conditions = append(conditions, emailOnlyFilterM)
	}

	searchJoins, searchConds, searchArgs :=
		e.buildAggregateSearchParts(ctx, parseAnalyticsSearch(opts.SearchQuery, defaultsToEmail(nil, nil, opts.AccountScopes)), groupBy, false)
	conditions = append(conditions, searchConds...)
	args = append(args, searchArgs...)

	return e.executeAggregate(
		ctx, groupBy, opts, searchJoins, conditions, args,
	)
}

func SQLiteMessageTypeCondition(alias string, messageTypes []string) (string, []any) {
	var conditions []string
	var args []any
	var exact []string
	includeEmail := false

	for _, typ := range messageTypes {
		typ = strings.TrimSpace(strings.ToLower(typ))
		if typ == "" {
			continue
		}
		if typ == MessageTypeEmail {
			includeEmail = true
			continue
		}
		exact = append(exact, typ)
	}

	col := parquetviews.MessageTypeDimension
	if alias != "" {
		col = alias + ".message_type"
	}
	if includeEmail {
		conditions = append(conditions,
			fmt.Sprintf("(%s = ? OR %s IS NULL OR %s = '')", col, col, col))
		args = append(args, MessageTypeEmail)
	}
	if len(exact) > 0 {
		placeholders := make([]string, len(exact))
		for i, typ := range exact {
			placeholders[i] = "?"
			args = append(args, typ)
		}
		conditions = append(conditions,
			fmt.Sprintf("%s IN (%s)", col, strings.Join(placeholders, ",")))
	}
	if len(conditions) == 0 {
		return "", nil
	}
	return "(" + strings.Join(conditions, " OR ") + ")", args
}

// buildAggregateSearchParts parses a search query for aggregate views
// and returns (joins, conditions, args). For Labels view with label
// search, filters the grouping column directly.
func (e *SQLiteEngine) buildAggregateSearchParts(
	ctx context.Context, q *search.Query, groupBy ViewType, rowIDs bool,
) (string, []string, []any) {
	if q.HasOR() {
		conditions, args := store.CombineOR(q, func(branch *search.Query) ([]string, []any) {
			_, conditions, args := e.buildAggregateSearchParts(ctx, branch, groupBy, true)
			return conditions, args
		})
		return "", conditions, args
	}
	if q.IsEmpty() {
		return "", nil, nil
	}

	var conditions []string
	var args []any

	// For Labels view with label search, filter the grouping
	// column (l.name) directly instead of adding a conflicting
	// label join. Strip labels from the parsed query before
	// building the generic parts.
	if groupBy == ViewLabels && len(q.Labels) > 0 {
		var labelParts []string
		for _, label := range q.Labels {
			labelParts = append(labelParts, foldedContainsExpression(e.dialect, "l.name"))
			args = append(args,
				"%"+escapeSQLiteLike(label)+"%")
		}
		conditions = append(conditions,
			"("+strings.Join(labelParts, " OR ")+")")
		q.Labels = nil
	}

	keyCondition := aggregateSearchKeyCondition(e.dialect, groupBy, "mr", "p", "l")
	if (len(q.TextTerms) > 0 || len(q.Exclude.TextTerms) > 0) && keyCondition != "" {
		textTerms := q.TextTerms
		exclTextTerms := q.Exclude.TextTerms
		q.TextTerms = nil
		q.Exclude.TextTerms = nil
		searchConds, searchArgs, ftsJoin := e.buildSearchCriteria(ctx, q, rowIDs, false)
		conditions = append(conditions, searchConds...)
		args = append(args, searchArgs...)
		if len(textTerms) > 0 {
			textConds, textArgs := e.buildAggregateTextSearchConditions(ctx, textTerms, keyCondition, false)
			conditions = append(conditions, textConds...)
			args = append(args, textArgs...)
		}
		if len(exclTextTerms) > 0 {
			textConds, textArgs := e.buildAggregateTextSearchConditions(ctx, exclTextTerms, keyCondition, true)
			conditions = append(conditions, textConds...)
			args = append(args, textArgs...)
		}
		return ftsJoin, conditions, args
	}

	searchConds, searchArgs, ftsJoin :=
		e.buildSearchCriteria(ctx, q, rowIDs, false)
	conditions = append(conditions, searchConds...)
	args = append(args, searchArgs...)

	// The only join buildSearchQueryParts emits is the optional FTS join;
	// all structured filters are EXISTS subqueries.
	return ftsJoin, conditions, args
}

func aggregateSearchKeyCondition(d querydialect.Dialect, groupBy ViewType, recipientAlias, participantAlias, labelAlias string) string {
	var name string
	switch groupBy {
	case ViewRecipients:
		name = eligibleParticipantNameExpr(participantAlias) + " || ' ' || " + eligibleParticipantEmailExpr(participantAlias)
	case ViewSenderNames, ViewRecipientNames:
		name = eligibleRecipientNameExpr(recipientAlias, participantAlias)
	case ViewLabels:
		return foldedContainsExpression(d, labelAlias+".name")
	default:
		return ""
	}
	if _, pg := d.(querydialect.PostgreSQL); !pg {
		return foldedContainsExpression(d, name)
	}
	// LIMIT 1 keeps PostgreSQL from pulling the privacy checks back into
	// the argument to msgvault_fold, which would prevent inlining.
	return "(SELECT " + foldedContainsExpression(d, "v.name") + " FROM (SELECT " + name + " AS name LIMIT 1) v)"
}

func aggregateStatsSearchKeyCondition(groupBy ViewType, keyConditions string) string {
	switch groupBy {
	case ViewSenderNames, ViewRecipients, ViewRecipientNames:
		scope := "mr_key.recipient_type IN ('to', 'cc', 'bcc')"
		if groupBy == ViewSenderNames {
			scope = "mr_key.recipient_type = 'from'"
		}
		if groupBy == ViewRecipients {
			scope += " AND p_key.email_address IS NOT NULL AND " + store.FullParticipantValueWhere("p_key.id", "'email'", "p_key.email_address")
		}
		return fmt.Sprintf(`EXISTS (
			SELECT 1 FROM message_recipients mr_key
			JOIN participants p_key ON p_key.id = mr_key.participant_id
			WHERE mr_key.message_id = m.id
			  AND %s AND (%s)
		)`, scope, keyConditions)
	case ViewLabels:
		return fmt.Sprintf(`EXISTS (
			SELECT 1 FROM message_labels ml_key
			JOIN labels l_key ON l_key.id = ml_key.label_id
			WHERE ml_key.message_id = m.id AND (%s)
		)`, keyConditions)
	default:
		return ""
	}
}

func (e *SQLiteEngine) buildAggregateTextSearchConditions(
	ctx context.Context, terms []string, keyCondition string, negate bool,
) ([]string, []any) {
	conditions := make([]string, 0, len(terms))
	var args []any
	hasFTS := e.hasFTSTable(ctx)
	for _, term := range terms {
		var textCondition string
		var textArgs []any
		if hasFTS {
			expr, arg := e.dialect.BuildFTSTerm([]string{term})
			if arg != "" && e.dialect.FTSJoin() != "" {
				expr = store.SQLiteFTSRowIDCondition(expr)
			}
			textCondition = expr
			if arg != "" {
				textArgs = append(textArgs, arg)
			}
		} else {
			textCondition = `(LOWER(COALESCE(m.subject, '')) LIKE LOWER(?) ESCAPE '\' OR LOWER(COALESCE(m.snippet, '')) LIKE LOWER(?) ESCAPE '\')`
			pattern := "%" + escapeSQLiteLike(term) + "%"
			textArgs = append(textArgs, pattern, pattern)
		}

		combined := "(" + textCondition + " OR " + keyCondition + ")"
		if negate {
			combined = "NOT COALESCE(" + combined + ", FALSE)"
		}
		conditions = append(conditions, combined)
		args = append(args, textArgs...)
		args = append(args, "%"+escapeSQLiteLike(term)+"%")
	}
	return conditions, args
}

func (e *SQLiteEngine) buildAggregateStatsSearchParts(
	ctx context.Context, q *search.Query, groupBy ViewType, rowIDs bool,
) ([]string, []any, string) {
	if q.HasOR() {
		conditions, args := store.CombineOR(q, func(branch *search.Query) ([]string, []any) {
			conditions, args, _ := e.buildAggregateStatsSearchParts(ctx, branch, groupBy, true)
			return conditions, args
		})
		return conditions, args, ""
	}
	keyCondition := aggregateSearchKeyCondition(e.dialect, groupBy, "mr_key", "p_key", "l_key")
	var conditions []string
	var args []any
	if groupBy == ViewLabels && (len(q.Labels) > 0 || len(q.TextTerms) > 0 || len(q.Exclude.TextTerms) > 0) {
		var labelRowConditions []string
		var labelRowArgs []any
		labelParts := make([]string, 0, len(q.Labels))
		for _, label := range q.Labels {
			labelParts = append(labelParts, foldedContainsExpression(e.dialect, "l_key.name"))
			labelRowArgs = append(labelRowArgs, "%"+escapeSQLiteLike(label)+"%")
		}
		if len(labelParts) > 0 {
			labelRowConditions = append(labelRowConditions,
				"("+strings.Join(labelParts, " OR ")+")")
		}
		q.Labels = nil

		if len(q.TextTerms) > 0 {
			textConditions, textArgs := e.buildAggregateTextSearchConditions(ctx, q.TextTerms, keyCondition, false)
			labelRowConditions = append(labelRowConditions, textConditions...)
			labelRowArgs = append(labelRowArgs, textArgs...)
			q.TextTerms = nil
		}
		if len(q.Exclude.TextTerms) > 0 {
			textConditions, textArgs := e.buildAggregateTextSearchConditions(ctx, q.Exclude.TextTerms, keyCondition, true)
			labelRowConditions = append(labelRowConditions, textConditions...)
			labelRowArgs = append(labelRowArgs, textArgs...)
			q.Exclude.TextTerms = nil
		}

		conditions = append(conditions,
			aggregateStatsSearchKeyCondition(groupBy, strings.Join(labelRowConditions, " AND ")))
		args = append(args, labelRowArgs...)
		searchConditions, searchArgs, ftsJoin := e.buildSearchCriteria(ctx, q, rowIDs, false)
		conditions = append(conditions, searchConditions...)
		args = append(args, searchArgs...)
		return conditions, args, ftsJoin
	}
	if (len(q.TextTerms) == 0 && len(q.Exclude.TextTerms) == 0) || keyCondition == "" {
		searchConditions, searchArgs, ftsJoin := e.buildSearchCriteria(ctx, q, rowIDs, false)
		conditions = append(conditions, searchConditions...)
		args = append(args, searchArgs...)
		return conditions, args, ftsJoin
	}

	textTerms := q.TextTerms
	exclTextTerms := q.Exclude.TextTerms
	q.TextTerms = nil
	q.Exclude.TextTerms = nil
	searchConditions, searchArgs, ftsJoin := e.buildSearchCriteria(ctx, q, rowIDs, false)
	conditions = append(conditions, searchConditions...)
	args = append(args, searchArgs...)
	var keyTextConditions []string
	var keyTextArgs []any
	if len(textTerms) > 0 {
		tc, ta := e.buildAggregateTextSearchConditions(ctx, textTerms, keyCondition, false)
		keyTextConditions = append(keyTextConditions, tc...)
		keyTextArgs = append(keyTextArgs, ta...)
	}
	if len(exclTextTerms) > 0 {
		tc, ta := e.buildAggregateTextSearchConditions(ctx, exclTextTerms, keyCondition, true)
		keyTextConditions = append(keyTextConditions, tc...)
		keyTextArgs = append(keyTextArgs, ta...)
	}
	conditions = append(conditions,
		aggregateStatsSearchKeyCondition(groupBy, strings.Join(keyTextConditions, " AND ")))
	args = append(args, keyTextArgs...)
	return conditions, args, ftsJoin
}

// executeAggregate is the shared implementation for Aggregate and SubAggregate.
func (e *SQLiteEngine) executeAggregate(ctx context.Context, groupBy ViewType, opts AggregateOptions, filterJoins string, filterConditions []string, args []any) ([]AggregateRow, error) {
	filterConditions, args = e.appendSearchScope(ctx, filterConditions, args, search.ParseOR(opts.SearchQuery))
	dim, err := aggDimensionForView(e.dialect, groupBy, opts.TimeGranularity)
	if err != nil {
		return nil, err
	}

	sort, err := sortClause(opts)
	if err != nil {
		return nil, err
	}

	limit := opts.Limit
	if limit == 0 {
		limit = 100
	}

	query := buildAggregateSQL(dim, filterJoins, filterConditions, sort)
	args = append(args, limit)
	return e.executeAggregateQuery(ctx, query, args)
}

// executeAggregateQuery runs an aggregate query and returns the results.
// Expects 6 columns: key, count, total_size, attachment_size, attachment_count, total_unique.
func (e *SQLiteEngine) executeAggregateQuery(ctx context.Context, query string, args []any) ([]AggregateRow, error) {
	rows, err := e.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("aggregate query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var results []AggregateRow
	for rows.Next() {
		var row AggregateRow
		if err := rows.Scan(&row.Key, &row.Count, &row.TotalSize, &row.AttachmentSize, &row.AttachmentCount, &row.TotalUnique); err != nil {
			return nil, fmt.Errorf("scan aggregate row: %w", err)
		}
		results = append(results, row)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate aggregate rows: %w", err)
	}

	return results, nil
}

// senderMessageBound counts distinct messages across both sender representations, including hidden ones.
const senderMessageBound = 5000

func (e *SQLiteEngine) effectiveSenderMessageBound() int {
	if e.senderMessageBoundOverride > 0 {
		return e.senderMessageBoundOverride
	}
	return senderMessageBound
}

// senderMatchSQL owns the address and same-row name rules for both query paths.
// A zero limit builds the EXISTS predicate; otherwise senderCandidateSQL applies it.
func senderMatchSQL(filter MessageFilter, limit int) (string, []any) {
	if filter.Sender == "" {
		return "", nil
	}
	address := `((mr_filter_from.is_relayed AND LOWER(mr_filter_from.email_address) = ?) OR (NOT mr_filter_from.is_relayed AND ` + eligibleParticipantAddressMatchSQL("p_filter_from") + `))`
	directAddress := `(` + eligibleParticipantAddressMatchSQL("p_direct_sender") + ` AND ` + identityindex.RelayAbsentExpr("m.id", "message_recipients") + `)`
	fromName, directName := "", ""
	fromArgs := []any{strings.ToLower(filter.Sender), filter.Sender, filter.Sender}
	directArgs := []any{filter.Sender, filter.Sender}
	if filter.SenderName != "" {
		fromName = " AND " + eligibleRecipientNameExpr("mr_filter_from", "p_filter_from") + " = ?"
		directName = " AND " + eligibleParticipantNameExpr("p_direct_sender") + " = ?"
		fromArgs = append(fromArgs, filter.SenderName)
		directArgs = append(directArgs, filter.SenderName)
	}
	if limit != 0 {
		direct := `SELECT m_direct.id FROM messages m_direct WHERE m_direct.sender_id IN (
            SELECT p_direct_sender.id FROM participants p_direct_sender WHERE ` + eligibleParticipantAddressMatchSQL("p_direct_sender") + directName + `)
            AND ` + identityindex.RelayAbsentExpr("m_direct.id", "message_recipients")
		from := `SELECT mr_filter_from.message_id AS id FROM message_recipients mr_filter_from
            JOIN participants p_filter_from ON p_filter_from.id = mr_filter_from.participant_id
            WHERE mr_filter_from.recipient_type = 'from' AND mr_filter_from.is_relayed AND LOWER(mr_filter_from.email_address) = ?` + fromName + `
            UNION ALL SELECT mr_filter_from.message_id AS id FROM message_recipients mr_filter_from
            JOIN participants p_filter_from ON p_filter_from.id = mr_filter_from.participant_id
            WHERE mr_filter_from.recipient_type = 'from' AND mr_filter_from.participant_id IN (SELECT p_eligible.id FROM participants p_eligible WHERE ` + eligibleParticipantAddressMatchSQL("p_eligible") + `)
            AND NOT mr_filter_from.is_relayed` + fromName
		fromArgs = []any{strings.ToLower(filter.Sender)}
		if filter.SenderName != "" {
			fromArgs = append(fromArgs, filter.SenderName)
		}
		fromArgs = append(fromArgs, filter.Sender, filter.Sender)
		if filter.SenderName != "" {
			fromArgs = append(fromArgs, filter.SenderName)
		}
		return senderCandidateSQL(direct, from, directArgs, fromArgs, limit)
	}
	return `(EXISTS (SELECT 1 FROM message_recipients mr_filter_from
  JOIN participants p_filter_from ON p_filter_from.id = mr_filter_from.participant_id
  WHERE mr_filter_from.message_id = m.id AND mr_filter_from.recipient_type = 'from' AND ` + address + fromName + `)
  OR (EXISTS (SELECT 1 FROM participants p_direct_sender WHERE p_direct_sender.id = m.sender_id AND ` + directAddress + directName + `)))`, append(fromArgs, directArgs...)
}

// senderCandidateSQL lists every sender message ID for a negative limit. A positive limit instead
// counts distinct messages, reading at most limit from each representation and skipping From
// deduplication when direct senders alone fill the limit.
func senderCandidateSQL(direct, from string, directArgs, fromArgs []any, limit int) (string, []any) {
	if limit < 0 {
		return direct + ` UNION ALL ` + from, slices.Concat(directArgs, fromArgs)
	}
	return `WITH direct(id) AS MATERIALIZED (` + direct + ` LIMIT ?) SELECT CASE WHEN (SELECT COUNT(*) FROM direct) = ? THEN ?
		ELSE (SELECT COUNT(*) FROM (SELECT id FROM direct UNION SELECT id FROM (SELECT DISTINCT id FROM (` + from + `) LIMIT ?))) END`,
		slices.Concat(directArgs, []any{limit, limit, limit}, fromArgs, []any{limit})
}

func (e *SQLiteEngine) appendIncomingScope(ctx context.Context, conditions []string, args []any) ([]string, []any) {
	if !sourcescope.IncomingRestricted(ctx) {
		return conditions, args
	}
	predicate, values := sourcescope.IncomingPredicate(ctx, "m.id", "m.source_id", e.dialect.UnicodeLowerExpression)
	return append(slices.Clone(conditions), predicate), append(slices.Clone(args), values...)
}

// appendSearchScope is appendIncomingScope for messages that a query selects. A
// caller who must not see sign-in codes cannot use the text of messages with one.
func (e *SQLiteEngine) appendSearchScope(ctx context.Context, conditions []string, args []any, q *search.Query) ([]string, []any) {
	conditions, args = e.appendIncomingScope(ctx, conditions, args)
	if sourcescope.HidesCodes(ctx) && q.TestsContent() {
		conditions = append(slices.Clone(conditions), sourcescope.CodeFreeCondition("m"))
	}
	return conditions, args
}

// ListMessages retrieves messages matching the filter.
func (e *SQLiteEngine) ListMessages(ctx context.Context, filter MessageFilter) ([]MessageSummary, error) {
	senderPredicate, senderArgs := senderMatchSQL(filter, 0)
	membership := false
	if _, sqlite := e.dialect.(querydialect.SQLite); sqlite && filter.Sender != "" {
		// Probe only indexed sender rows, before visibility, name, or other filters.
		bound := e.effectiveSenderMessageBound()
		candidateSQL, candidateArgs := senderMatchSQL(MessageFilter{Sender: filter.Sender}, bound+1)
		var count int
		if err := e.QueryRowContext(ctx, candidateSQL, candidateArgs...).Scan(&count); err != nil {
			return nil, fmt.Errorf("probe sender candidates: %w", err)
		}
		if count <= bound {
			candidateSQL, senderArgs = senderMatchSQL(filter, -1)
			senderPredicate = "m.id IN (" + candidateSQL + ")"
			membership = true
		}
	}
	sourceColumn := "m.source_id"
	if filter.Sorting.Field == MessageSortByDate && filter.ConversationID == nil {
		sourceColumn = e.dialect.SourceTimelineColumn()
	}
	filterJoins, conditions, args := e.buildFilterWithSender(filter, sourceColumn, senderPredicate, senderArgs)
	conditions, args = appendIDFilter(conditions, args, sourceColumn, nil, sourcescope.IDs(ctx))
	conditions, args = e.appendIncomingScope(ctx, conditions, args)

	// IN and EXISTS predicates keep each matching message to one row, so
	// SELECT DISTINCT is unnecessary (and avoided per the SQL guideline:
	// never DISTINCT + JOIN). The displayed sender uses a scalar subquery
	// with LIMIT 1 so multiple 'from' rows still produce one result row.
	orderBy, err := messageOrderBy(filter.Sorting)
	if err != nil {
		return nil, err
	}

	limit := filter.Pagination.Limit
	if limit == 0 {
		limit = 500
	}

	whereClause := "1=1"
	if len(conditions) > 0 {
		whereClause = strings.Join(conditions, " AND ")
	}
	offset := filter.Pagination.Offset
	if _, pg := e.dialect.(querydialect.PostgreSQL); membership || pg && orderBy == newestFirstOrder {
		// Sort and page candidates before resolving display names and conversations.
		// Otherwise those lookups run for every candidate before the sort's LIMIT.
		page, pageArgs := e.pageIDs(filterJoins, whereClause, orderBy, args, limit, offset)
		whereClause, args, filterJoins, offset = "m.id IN ("+page+")", pageArgs, "", 0
	}

	query := fmt.Sprintf(`
		SELECT
			m.id,
			m.source_id,
			m.source_message_id,
			m.conversation_id,
			COALESCE(conv.source_conversation_id, ''),
			COALESCE(m.subject, ''),
			COALESCE(m.snippet, ''),
			%s,
			%s,
			%s,
			m.sent_at,
			COALESCE(m.size_estimate, 0),
			m.has_attachments,
			m.hidden_text_present,
			m.attachment_count,
			m.deleted_from_source_at,
			COALESCE(m.message_type, ''),
			COALESCE(conv.title, '')
		FROM messages m
		%s
		LEFT JOIN conversations conv ON conv.id = m.conversation_id
		%s
		WHERE %s
		ORDER BY %s
		LIMIT ? OFFSET ?
	`, eligibleSenderEmailExpr("p_sender"), eligibleRecipientNameExpr("mr_from", "p_sender"), eligibleParticipantPhoneExpr("p_sender"), sqliteSenderJoin, filterJoins, whereClause, orderBy)

	args = append(args, limit, offset)

	rows, err := e.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list messages: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var results []MessageSummary
	for rows.Next() {
		var msg MessageSummary
		var sentAt sql.NullTime
		var deletedAt sql.NullTime
		if err := rows.Scan(
			&msg.ID,
			&msg.SourceID,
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

	// Fetch labels for each message (batch would be more efficient but this is simpler)
	if len(results) > 0 {
		if err := fetchParticipantsForMessageList(ctx, store.ReadDBContext(ctx, e.db), e.dialect.Rebind, results); err != nil {
			return nil, fmt.Errorf("fetch participants: %w", err)
		}
		if err := e.fetchLabelsForMessages(ctx, results); err != nil {
			return nil, fmt.Errorf("fetch labels: %w", err)
		}
	}

	return results, nil
}

// messageSummaryIDChunk caps how many ids GetMessageSummariesByIDs binds into
// a single IN-list statement — for the base summary query and for the
// per-message label/participant hydration that follows it. SQLite refuses a
// statement carrying more than 32766 bound parameters by default, and one id
// is one parameter here; the eval command's dense vector/hybrid modes can
// over-fetch a ranked result set well past that at a large -n. This engine
// is dialect-agnostic (SQLite and PostgreSQL share it), and PostgreSQL's own
// parameter ceiling is far higher, so chunking — rather than a SQLite-only
// rewrite of the IN clause — is the one code path that stays correct on both.
const messageSummaryIDChunk = 500

// GetMessageSummariesByIDs returns summary rows (no body, no raw
// MIME) for the supplied IDs in the same order as ids. Missing IDs
// are silently dropped. Designed for vector/hybrid search hit
// hydration: ~3 SQL round-trips total (one base query + one labels
// batch) regardless of len(ids), versus 7N round-trips when callers
// loop GetMessage per hit.
func (e *SQLiteEngine) GetMessageSummariesByIDs(ctx context.Context, ids []int64) ([]MessageSummary, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	byID := make(map[int64]MessageSummary, len(ids))
	for start := 0; start < len(ids); start += messageSummaryIDChunk {
		end := min(start+messageSummaryIDChunk, len(ids))
		if err := e.fetchMessageSummariesByIDsInto(ctx, ids[start:end], byID); err != nil {
			return nil, err
		}
	}

	// Reassemble in caller-order so search rank is preserved.
	results := make([]MessageSummary, 0, len(byID))
	for _, id := range ids {
		if m, ok := byID[id]; ok {
			results = append(results, m)
		}
	}
	// Chunked for the same reason the base query above is: fetchLabelsForMessages
	// binds one parameter per message id into its own IN-list, and results here
	// can carry as many ids as the caller originally asked to hydrate.
	for start := 0; start < len(results); start += messageSummaryIDChunk {
		end := min(start+messageSummaryIDChunk, len(results))
		if err := e.fetchLabelsForMessages(ctx, results[start:end]); err != nil {
			return nil, fmt.Errorf("fetch labels: %w", err)
		}
	}
	return results, nil
}

// fetchMessageSummariesByIDsInto runs one chunk's IN-list query and merges
// its rows into byID, keyed by message id.
func (e *SQLiteEngine) fetchMessageSummariesByIDsInto(
	ctx context.Context, ids []int64, byID map[int64]MessageSummary,
) error {
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	q := fmt.Sprintf(`
		SELECT
			m.id,
			m.source_id,
			m.source_message_id,
			m.conversation_id,
			COALESCE(conv.source_conversation_id, ''),
			COALESCE(m.subject, ''),
			COALESCE(m.snippet, ''),
			%s,
			%s,
			%s,
			m.sent_at,
			COALESCE(m.size_estimate, 0),
			m.has_attachments,
			m.hidden_text_present,
			m.attachment_count,
			m.deleted_from_source_at,
			COALESCE(m.message_type, ''),
			COALESCE(conv.title, '')
		FROM messages m
		%s
		LEFT JOIN conversations conv ON conv.id = m.conversation_id
		WHERE m.id IN (%s) AND %s
	`, eligibleSenderEmailExpr("p_sender"), eligibleRecipientNameExpr("mr_from", "p_sender"), eligibleParticipantPhoneExpr("p_sender"), sqliteSenderJoin, strings.Join(placeholders, ","), store.LiveMessagesWhere("m", true)+" AND "+store.FullMessageWhere("m"))

	rows, err := e.QueryContext(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("get message summaries by ids: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var msg MessageSummary
		var sentAt sql.NullTime
		var deletedAt sql.NullTime
		if err := rows.Scan(
			&msg.ID,
			&msg.SourceID,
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
			return fmt.Errorf("scan message: %w", err)
		}
		if sentAt.Valid {
			msg.SentAt = sentAt.Time
		}
		if deletedAt.Valid {
			msg.DeletedAt = &deletedAt.Time
		}
		byID[msg.ID] = msg
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate messages: %w", err)
	}
	return nil
}

func (e *SQLiteEngine) fetchLabelsForMessages(ctx context.Context, messages []MessageSummary) error {
	return fetchLabelsForMessageList(ctx, store.ReadDBContext(ctx, e.db), e.dialect.Rebind, messages)
}

// GetMessage retrieves a full message by internal ID.
func (e *SQLiteEngine) GetMessage(ctx context.Context, id int64) (*MessageDetail, error) {
	return e.getMessageByQuery(ctx, "m.id = ?", id)
}

// GetMessageBySourceID treats nil sources as unrestricted and empty sources as no matches.
func (e *SQLiteEngine) GetMessageBySourceID(ctx context.Context, sourceMessageID string, sourceIDs []int64) (*MessageDetail, error) {
	conditions, args := appendSourceFilter([]string{"m.source_message_id = ?"}, []any{sourceMessageID}, "m.", nil, sourceIDs)
	return e.getMessageByQuery(ctx, strings.Join(conditions, " AND "), args...)
}

func (e *SQLiteEngine) getMessageByQuery(ctx context.Context, whereClause string, args ...any) (*MessageDetail, error) {
	conditions, values := e.appendIncomingScope(ctx, []string{whereClause}, args)
	whereClause, args = strings.Join(conditions, " AND "), values
	return getMessageByQueryShared(ctx, store.ReadDBContext(ctx, e.db), e.dialect.Rebind, e.dialect.UnicodeLowerExpression, whereClause, args...)
}

// GetAttachment retrieves attachment metadata by ID.
func (e *SQLiteEngine) GetAttachment(ctx context.Context, id int64) (*AttachmentInfo, error) {
	conditions, args := appendSourceFilter([]string{"a.id = ?", store.LiveMessagesWhere("m", false)}, []any{id}, "m.", nil, sourcescope.IDs(ctx))
	conditions, args = e.appendIncomingScope(ctx, conditions, args)
	var att AttachmentInfo
	var sourceAttachmentID string
	err := e.QueryRowContext(ctx, `
		SELECT a.id, COALESCE(a.message_id, 0), COALESCE(m.source_id, 0), COALESCE(a.filename, ''), COALESCE(a.mime_type, ''), COALESCE(a.size, 0), COALESCE(a.content_hash, ''), COALESCE(a.storage_path, ''), COALESCE(a.source_attachment_id, '')
		FROM attachments a LEFT JOIN messages m ON m.id = a.message_id
		WHERE `+strings.Join(conditions, " AND "), args...).Scan(&att.ID, &att.MessageID, &att.SourceID, &att.Filename, &att.MimeType, &att.Size, &att.ContentHash, &att.StoragePath, &sourceAttachmentID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil //nolint:nilnil // Engine.GetAttachment uses (nil, nil) for not-found; callers branch on the nil result
	}
	if err != nil {
		return nil, fmt.Errorf("get attachment: %w", err)
	}
	var receiptHash string
	att.ContentHash, receiptHash = ledger.AttachmentReadHashes(att.ContentHash, att.StoragePath, sourceAttachmentID)
	if isURLStoragePath(att.StoragePath) {
		att.URL = att.StoragePath
		att.ContentHash = ""
		att.StoragePath = ""
	}
	refs, err := ledger.LoadDocbankAttachmentRefs(ctx, store.ReadDBContext(ctx, e.db), e.dialect.Rebind, "", []string{receiptHash})
	if err != nil {
		return nil, err
	}
	att.Docbank = refs[strings.ToLower(receiptHash)]
	return &att, nil
}

// GetAttachmentsByHash retrieves all attachment metadata matching a content
// hash in stable ID order.
func (e *SQLiteEngine) GetAttachmentsByHash(ctx context.Context, contentHash string) ([]AttachmentInfo, error) {
	contentHash = strings.ToLower(contentHash)
	path := attachmentCASPath(contentHash)
	if path == "" {
		// Missing media can have both an empty hash and an empty path.
		return nil, nil
	}
	predicate, scopeArgs := sourcescope.IncomingPredicate(ctx, "m.id", "m.source_id", e.dialect.UnicodeLowerExpression)
	args := append([]any{contentHash, path}, scopeArgs...)
	rows, err := e.QueryContext(ctx, `
		SELECT a.id, a.message_id, COALESCE(m.source_id, 0), COALESCE(a.filename, ''), COALESCE(a.mime_type, ''), COALESCE(a.size, 0), COALESCE(a.content_hash, ''), COALESCE(a.storage_path, '')
		FROM attachments a LEFT JOIN messages m ON m.id = a.message_id
		WHERE (LOWER(a.content_hash) = ? OR (COALESCE(a.content_hash, '') = '' AND a.storage_path = ?))
		  AND `+store.LiveMessagesWhere("m", false)+` AND `+predicate+`
		ORDER BY a.id
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("get attachments by hash: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var attachments []AttachmentInfo
	for rows.Next() {
		var att AttachmentInfo
		if err := rows.Scan(&att.ID, &att.MessageID, &att.SourceID, &att.Filename, &att.MimeType, &att.Size, &att.ContentHash, &att.StoragePath); err != nil {
			return nil, fmt.Errorf("scan attachment by hash: %w", err)
		}
		att.ContentHash = ledger.AttachmentContentHash(att.ContentHash, att.StoragePath)
		attachments = append(attachments, att)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate attachments by hash: %w", err)
	}
	return attachments, nil
}

// GetMessageRaw returns the decompressed raw MIME data for a message.
func (e *SQLiteEngine) GetMessageRaw(ctx context.Context, id int64) ([]byte, error) {
	return getMessageRawShared(ctx, store.ReadDBContext(ctx, e.db), e.dialect.Rebind, id)
}

// ListVirtualAccounts reads the virtual account catalog from the archive.
func (e *SQLiteEngine) ListVirtualAccounts(ctx context.Context) (map[int64][]store.VirtualAccount, error) {
	return store.ReadVirtualAccountsContext(ctx, e.db, e.dialect.Rebind, e.dialect.UnicodeLowerExpression)
}

// ListAccounts returns all source accounts.
func (e *SQLiteEngine) ListAccounts(ctx context.Context) ([]AccountInfo, error) {
	conditions, args := appendIDFilter([]string{"TRUE"}, nil, "id", nil, sourcescope.IDs(ctx))
	where := strings.Join(conditions, " AND ")
	rows, err := e.QueryContext(ctx, `
		SELECT id, source_type, identifier, COALESCE(display_name, ''), last_sync_at
		FROM sources WHERE `+where+`
		ORDER BY identifier
	`, args...)
	if err != nil {
		return nil, fmt.Errorf("list accounts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var accounts []AccountInfo
	for rows.Next() {
		var acc AccountInfo
		var lastSyncAt sql.NullTime
		if err := rows.Scan(&acc.ID, &acc.SourceType, &acc.Identifier, &acc.DisplayName, &lastSyncAt); err != nil {
			return nil, fmt.Errorf("scan account: %w", err)
		}
		if lastSyncAt.Valid {
			syncedAt := lastSyncAt.Time.UTC()
			acc.LastSyncAt = &syncedAt
		}
		accounts = append(accounts, acc)
	}

	return accounts, rows.Err()
}

func (e *SQLiteEngine) appendIncomingLabelScope(ctx context.Context, labelConditions []string, labelArgs []any) ([]string, []any) {
	if sourcescope.IncomingRestricted(ctx) {
		predicate, values := sourcescope.IncomingPredicate(ctx, "m.id", "m.source_id", e.dialect.UnicodeLowerExpression)
		visible := "EXISTS (SELECT 1 FROM message_labels ml JOIN messages m ON m.id = ml.message_id WHERE ml.label_id = labels.id AND m.source_id = labels.source_id AND " + predicate + ")"
		if ids := sourcescope.UnrestrictedIncomingSourceIDs(ctx); len(ids) > 0 {
			visible = "labels.source_id IN (" + strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",") + ") OR " + visible
			for _, id := range ids {
				labelArgs = append(labelArgs, id)
			}
		}
		labelConditions = append(labelConditions, "("+visible+")")
		labelArgs = append(labelArgs, values...)
	}
	return labelConditions, labelArgs
}

// GetTotalStats returns overall statistics.
func (e *SQLiteEngine) GetTotalStats(ctx context.Context, opts StatsOptions) (*TotalStats, error) {
	stats := &TotalStats{}

	// Build search conditions when SearchQuery is set.
	var searchConditions []string
	var searchArgs []any
	var searchFTSJoin string
	if opts.SearchQuery != "" {
		searchConditions, searchArgs, searchFTSJoin =
			e.buildAggregateStatsSearchParts(ctx, parseAnalyticsSearch(opts.SearchQuery, !opts.SearchScope && defaultsToEmail(nil, opts.Filter, nil)), opts.GroupBy, false)
	}

	// Build WHERE clause for messages — always use m. prefix since we alias
	// the messages table for compatibility with search joins.
	var conditions []string
	var args []any
	if filter := effectiveStatsFilter(opts); filter != nil {
		_, conditions, args = e.buildFilterJoinsAndConditions(*filter)
		if filter.MessageType == "" && shouldDefaultStatsToEmail(opts) {
			conditions = append(conditions, emailOnlyFilterM)
		}
	} else {
		// Generic analytics default to email; search-result stats opt into the
		// broader search scope. NULL and '' are legacy email rows.
		// Exclude rows soft-deleted by deduplicate; gate source-deleted on
		// opts.HideDeletedFromSource via the helper.
		if shouldDefaultStatsToEmail(opts) {
			conditions = append(conditions, emailOnlyFilterM)
		}
		conditions = append(conditions, store.LiveMessagesWhere("m", opts.HideDeletedFromSource), store.FullMessageWhere("m"))
		conditions, args = appendSourceFilter(
			conditions, args, "m.", opts.SourceID, opts.SourceIDs,
		)
		if opts.WithAttachmentsOnly {
			conditions = append(conditions, e.dialect.BoolTrueExpr("m.has_attachments"))
		}
	}
	conditions, args = appendSourceFilter(conditions, args, "m.", nil, sourcescope.IDs(ctx))
	conditions, args = e.appendSearchScope(ctx, conditions, args, search.ParseOR(opts.SearchQuery))
	// Merge search conditions
	conditions = append(conditions, searchConditions...)
	args = append(args, searchArgs...)

	whereClause := "1=1"
	if len(conditions) > 0 {
		whereClause = strings.Join(conditions, " AND ")
	}

	// Build join clause for search. buildSearchQueryParts only ever emits
	// the optional FTS join (every structured filter is an EXISTS
	// subquery), so the FTS join is the sole join template here.
	joinClause := ""
	if searchFTSJoin != "" {
		joinClause += searchFTSJoin + "\n"
	}
	if statsUseMatchingPopulation(opts) {
		return e.getSearchMatchStats(ctx, conditions, args, searchFTSJoin)
	}

	// Message stats — when the FTS join is present, use a subquery so the
	// outer COUNT sees only messages rows. The FTS JOIN is 1:1, and the
	// search filters from buildSearchQueryParts are all EXISTS-based (no
	// 1:N multiplication). SELECT without DISTINCT is correct and avoids the
	// PostgreSQL restriction that bans SELECT DISTINCT in subqueries with ORDER BY.
	var msgQuery string
	if joinClause != "" {
		msgQuery = fmt.Sprintf(`
			SELECT
				COUNT(*),
				COALESCE(SUM(CASE WHEN deleted_from_source_at IS NULL THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(CASE WHEN deleted_from_source_at IS NOT NULL THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(size_estimate), 0)
			FROM messages
			WHERE id IN (
				SELECT m.id FROM messages m
				%s
				WHERE %s
			)
		`, joinClause, whereClause)
	} else {
		msgQuery = fmt.Sprintf(`
			SELECT
				COUNT(*),
				COALESCE(SUM(CASE WHEN m.deleted_from_source_at IS NULL THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(CASE WHEN m.deleted_from_source_at IS NOT NULL THEN 1 ELSE 0 END), 0),
				COALESCE(SUM(size_estimate), 0)
			FROM messages m
			WHERE %s
		`, whereClause)
	}

	// Attachment stats — use IN subquery only when search joins are present.
	var attQuery string
	if joinClause != "" {
		attQuery = fmt.Sprintf(`
			SELECT COUNT(*), COALESCE(SUM(a.size), 0)
			FROM attachments a
			WHERE a.message_id IN (
				SELECT m.id FROM messages m
				%s
				WHERE %s
			)
		`, joinClause, whereClause)
	} else {
		attQuery = fmt.Sprintf(`
			SELECT COUNT(*), COALESCE(SUM(a.size), 0)
			FROM attachments a
			JOIN messages m ON m.id = a.message_id
			WHERE %s
		`, whereClause)
	}

	// Inventory counts include permitted accounts and labels with no messages.
	labelConditions, labelArgs := appendSourceFilter([]string{"TRUE"}, nil, "", opts.SourceID, nil)
	labelConditions, labelArgs = appendSourceFilter(labelConditions, labelArgs, "", nil, sourcescope.IDs(ctx))
	labelConditions, labelArgs = e.appendIncomingLabelScope(ctx, labelConditions, labelArgs)
	accountConditions, accountArgs := appendIDFilter([]string{"TRUE"}, nil, "id", opts.SourceID, nil)
	accountConditions, accountArgs = appendIDFilter(accountConditions, accountArgs, "id", nil, sourcescope.IDs(ctx))

	if err := store.RunIndependentReads(ctx, e.db,
		func(ctx context.Context) error {
			if err := e.QueryRowContext(ctx, msgQuery, args...).Scan(
				&stats.MessageCount,
				&stats.ActiveMessageCount,
				&stats.SourceDeletedMessageCount,
				&stats.TotalSize,
			); err != nil {
				return fmt.Errorf("message stats: %w", err)
			}
			return nil
		},
		func(ctx context.Context) error {
			if err := e.QueryRowContext(ctx, attQuery, args...).Scan(&stats.AttachmentCount, &stats.AttachmentSize); err != nil {
				return fmt.Errorf("attachment stats: %w", err)
			}
			return nil
		},
		func(ctx context.Context) error {
			if err := e.QueryRowContext(ctx, "SELECT COUNT(DISTINCT "+e.dialect.UnicodeLowerExpression("name")+") FROM labels WHERE "+strings.Join(labelConditions, " AND "), labelArgs...).Scan(&stats.LabelCount); err != nil {
				return fmt.Errorf("label count: %w", err)
			}
			return nil
		},
		func(ctx context.Context) error {
			if err := e.QueryRowContext(ctx, "SELECT COUNT(*) FROM sources WHERE "+strings.Join(accountConditions, " AND "), accountArgs...).Scan(&stats.AccountCount); err != nil {
				return fmt.Errorf("account count: %w", err)
			}
			return nil
		},
	); err != nil {
		return nil, err
	}

	return stats, nil
}

func statsUseMatchingPopulation(opts StatsOptions) bool {
	return opts.Filter != nil ||
		opts.SearchScope ||
		opts.SourceID != nil ||
		opts.SourceIDs != nil ||
		opts.WithAttachmentsOnly ||
		opts.HideDeletedFromSource ||
		opts.SearchQuery != ""
}

// GetDeletionTargetsByFilter returns source-bound message targets matching a filter.
// This is more efficient than ListMessages when you only need the IDs.
//
// All filter predicates that would otherwise need 1:N joins
// (recipients, labels) are expressed as EXISTS subqueries so messages
// can never appear in the result set more than once. Without that, we
// would need SELECT DISTINCT — and PostgreSQL rejects SELECT DISTINCT
// when ORDER BY references columns not in the SELECT list, breaking
// the "most recent first" ordering callers (MCP, TUI) depend on under
// Pagination.Limit. The EXISTS form also matches the SQL guidance in
// CLAUDE.md ("Never use SELECT DISTINCT with JOINs — use EXISTS").
func (e *SQLiteEngine) GetDeletionTargetsByFilter(ctx context.Context, filter MessageFilter) ([]DeletionTarget, error) {
	var conditions []string
	var args []any

	// Exclude remote-deleted and dedup-soft-deleted messages.
	// Always pass true: this surface feeds remote-deletion staging and
	// must never honor an opt-in.
	conditions = append(conditions, store.LiveMessagesWhere("m", true), store.FullMessageWhere("m"), ArchiveOnlyDeletionTargetGuard)
	if filter.HasEmptyTargets() {
		_, emptyConditions, emptyArgs := e.buildFilterJoinsAndConditions(MessageFilter{
			EmptyValueTargets:     filter.EmptyValueTargets,
			HideDeletedFromSource: true,
		})
		conditions = append(conditions, emptyConditions...)
		args = append(args, emptyArgs...)
	}

	conditions, args = appendSourceFilter(conditions, args, "m.", filter.SourceID, filter.SourceIDs)
	conditions, args = appendAccountScopeConditions(conditions, args, filter.AccountScopes, "m")
	if filter.ConversationID != nil {
		conditions = append(conditions, "m.conversation_id = ?")
		args = append(args, *filter.ConversationID)
	}
	if filter.MessageType != "" {
		condition, conditionArgs := SQLiteMessageTypeCondition("m", []string{filter.MessageType})
		if condition != "" {
			conditions = append(conditions, condition)
			args = append(args, conditionArgs...)
		}
	}
	conditions, args = appendExactListIDCondition(e.dialect, conditions, args, "m.list_id", filter.ListID)
	if filter.WithAttachmentsOnly {
		conditions = append(conditions, e.dialect.BoolTrueExpr("m.has_attachments"))
	}

	// Scope to sources that can delete at the source — this function is
	// used for deletion/staging workflows and must not return WhatsApp or
	// other source IDs. 1:1 with messages, so kept as a
	// JOIN; the other filter predicates below use EXISTS to stay
	// non-multiplicative.
	joins := []string{`JOIN sources s_gmail ON s_gmail.id = m.source_id AND s_gmail.source_type IN ` + DeletableSourceTypesSQL}

	// Resolve participant filters through the same eligibility-aware builder
	// that aggregates and message lists use. A name or address supported only
	// by a cold room must not stage messages the displayed group excludes.
	if filter.Sender != "" || filter.SenderName != "" || filter.Recipient != "" ||
		filter.RecipientName != "" || filter.Domain != "" {
		_, participantConditions, participantArgs := e.buildFilterJoinsAndConditions(MessageFilter{
			Sender: filter.Sender, SenderName: filter.SenderName,
			Recipient: filter.Recipient, RecipientName: filter.RecipientName,
			Domain: filter.Domain, HideDeletedFromSource: true,
		})
		conditions = append(conditions, participantConditions...)
		args = append(args, participantArgs...)
	}

	if filter.Label != "" {
		conditions = append(conditions, `EXISTS (
			SELECT 1 FROM message_labels ml
			JOIN labels l ON l.id = ml.label_id
			WHERE ml.message_id = m.id AND `+exactLabelCondition(e.dialect, "l.name")+`
		)`)
		args = append(args, filter.Label)
	}

	if filter.TimeRange.Period != "" {
		// Infer granularity from TimePeriod format if not explicitly set
		granularity := filter.TimeRange.Granularity
		if granularity == TimeYear && len(filter.TimeRange.Period) > 4 {
			switch len(filter.TimeRange.Period) {
			case 7:
				granularity = TimeMonth
			case 10:
				granularity = TimeDay
			}
		}

		var gran string
		switch granularity {
		case TimeYear:
			gran = "year"
		case TimeMonth:
			gran = querydialect.TimeGranularityMonth
		case TimeDay:
			gran = querydialect.TimeGranularityDay
		default:
			gran = querydialect.TimeGranularityMonth
		}
		timeExpr := e.dialect.TimeTruncExpression("m.sent_at", gran)
		conditions = append(conditions, timeExpr+" = ?")
		args = append(args, filter.TimeRange.Period)
	}

	if filter.After != nil {
		conditions = append(conditions, e.dialect.DateComparison("m.sent_at", ">="))
		args = append(args, e.dialect.DateParam(*filter.After))
	}
	if filter.Before != nil {
		conditions = append(conditions, e.dialect.DateComparison("m.sent_at", "<"))
		args = append(args, e.dialect.DateParam(*filter.Before))
	}

	// Build query - only add LIMIT if explicitly set. DISTINCT is not
	// needed because every multiplicative filter is now an EXISTS
	// subquery; messages.id is PK so each row contributes exactly one
	// source_message_id.
	query := fmt.Sprintf(`
		SELECT m.id, m.source_id, s_gmail.source_type, s_gmail.identifier, m.source_message_id
		FROM messages m
		%s
		WHERE %s
		ORDER BY m.sent_at DESC, m.id DESC
	`, strings.Join(joins, "\n"), strings.Join(conditions, " AND "))

	// Only add LIMIT if explicitly set (0 means no limit)
	if filter.Pagination.Limit > 0 {
		query += " LIMIT ?"
		args = append(args, filter.Pagination.Limit)
	}

	rows, err := e.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get deletion targets: %w", err)
	}
	defer func() { _ = rows.Close() }()

	return collectDeletionTargets(rows)
}

// GetDeletionTargetsBySearch resolves one exact filtered search population in
// a single database query. This avoids LIMIT/OFFSET drift while a live archive
// is receiving new messages.
func (e *SQLiteEngine) GetDeletionTargetsBySearch(
	ctx context.Context,
	searchQuery *search.Query,
	filter MessageFilter,
	mode DeletionSearchMode,
) ([]DeletionTarget, error) {
	if searchQuery == nil {
		return nil, errors.New("deletion search query is required")
	}
	if searchQuery.IncludeCold {
		return nil, errors.New("include:cold is for lexical search only; remove it before selecting provider deletion targets")
	}
	if err := searchQuery.Err(); err != nil {
		return nil, fmt.Errorf("invalid search query: %w", err)
	}

	filter = filter.Clone()
	filter.Pagination = Pagination{}
	filter.HideDeletedFromSource = true

	searchScope := *searchQuery
	searchScope.HideDeleted = true
	searchScope.DeletionScope = search.DeletionScopeActive
	var searchConditions []string
	var searchArgs []any
	var searchJoin string
	switch mode {
	case DeletionSearchFast:
		// Select the same full-only population as displayed lexical results,
		// including candidate optimizations and structured scopes.
		searchConditions, searchArgs, searchJoin = e.buildFilteredMetadataSearchQueryParts(ctx, &searchScope, filter)
	case DeletionSearchDeep:
		searchConditions, searchArgs, searchJoin = e.buildFilteredDeepSearchQueryParts(ctx, &searchScope, filter)
	default:
		return nil, fmt.Errorf("unsupported deletion search mode %q", mode)
	}
	searchConditions = append(searchConditions, ArchiveOnlyDeletionTargetGuard)

	queryText := fmt.Sprintf(`
		SELECT m.id, m.source_id, s_gmail.source_type, s_gmail.identifier,
		       m.source_message_id
		FROM messages m
		JOIN sources s_gmail ON s_gmail.id = m.source_id AND s_gmail.source_type IN `+DeletableSourceTypesSQL+`
		%s
		WHERE %s
		ORDER BY m.sent_at DESC, m.id DESC
	`, searchJoin, strings.Join(searchConditions, " AND "))

	rows, err := e.QueryContext(ctx, queryText, searchArgs...)
	if err != nil {
		return nil, fmt.Errorf("get deletion targets by search: %w", err)
	}
	defer func() { _ = rows.Close() }()

	return collectDeletionTargets(rows)
}

// GetDeletionTargetsBySearchBounded preserves the search backend's result
// semantics while resolving a capped set of exact, eligible deletion targets.
// Search results are hydrated by message ID using the executable source types.
func (e *SQLiteEngine) GetDeletionTargetsBySearchBounded(
	ctx context.Context,
	searchQuery *search.Query,
	filter MessageFilter,
	mode DeletionSearchMode,
	maxResults int,
) ([]DeletionTarget, int, error) {
	return resolveBoundedDeletionTargets(
		ctx, searchQuery, filter, mode, maxResults,
		e.SearchFast, e.SearchDeep, e,
	)
}

func (e *SQLiteEngine) executableDeletionTargetsByMessageIDs(ctx context.Context, ids []int64) ([]DeletionTarget, error) {
	return deletionTargetsByMessageIDsChunked(ctx, ids, func(ctx context.Context, ids []int64) ([]deletionTargetRow, error) {
		return e.deletionTargetsForMessageIDChunk(ctx, ids, executableDeletionSourceTypesSQL)
	})
}

// GetDeletionTargetsByAggregateSearch resolves the message set that produced
// one aggregate row, including the aggregate view's own search semantics.
func (e *SQLiteEngine) GetDeletionTargetsByAggregateSearch(
	ctx context.Context,
	searchQuery string,
	filter MessageFilter,
	groupBy ViewType,
	key string,
) ([]DeletionTarget, error) {
	parsed := parseAnalyticsSearch(searchQuery, defaultsToEmail(nil, &filter, nil))
	if err := parsed.Err(); err != nil {
		return nil, fmt.Errorf("invalid aggregate search query: %w", err)
	}

	filter = filter.Clone()
	filter.Pagination = Pagination{}
	if parsed.IncludeCold {
		return nil, errors.New("include:cold is for lexical search only; remove it before selecting provider deletion targets")
	}
	filter.HideDeletedFromSource = true
	filterJoins, conditions, args := e.buildFilterJoinsAndConditions(filter)
	conditions = append(conditions, ArchiveOnlyDeletionTargetGuard)
	timeGranularity := filter.TimeRange.Granularity
	if groupBy == ViewTime {
		timeGranularity = inferTimeGranularity(timeGranularity, key)
	}
	dim, err := aggDimensionForView(e.dialect, groupBy, timeGranularity)
	if err != nil {
		return nil, err
	}
	searchJoin, searchConditions, searchArgs := e.buildAggregateSearchParts(ctx, parsed, groupBy, false)
	conditions = append(conditions, searchConditions...)
	args = append(args, searchArgs...)
	if dim.whereExpr != "" {
		conditions = append(conditions, dim.whereExpr)
	}
	switch groupBy {
	case ViewLabels:
		conditions = append(conditions, exactLabelCondition(e.dialect, "l.name"))
		args = append(args, key)
	case ViewLists:
		conditions, args = appendExactListIDCondition(e.dialect, conditions, args, "m.list_id", key)
	default:
		conditions = append(conditions, fmt.Sprintf("COALESCE(%s, '') = ?", dim.keyExpr))
		args = append(args, key)
	}

	joins := dim.joins
	if filterJoins != "" {
		joins += "\n" + filterJoins
	}
	if searchJoin != "" {
		joins += "\n" + searchJoin
	}
	queryText := fmt.Sprintf(`
		SELECT m.id, m.source_id, s_gmail.source_type, s_gmail.identifier,
		       m.source_message_id
		FROM messages m
		JOIN sources s_gmail ON s_gmail.id = m.source_id AND s_gmail.source_type IN `+DeletableSourceTypesSQL+`
		WHERE m.id IN (
			SELECT m.id
			FROM messages m
			%s
			WHERE %s
			GROUP BY m.id
		)
		ORDER BY m.sent_at DESC, m.id DESC
	`, joins, strings.Join(conditions, " AND "))

	rows, err := e.QueryContext(ctx, queryText, args...)
	if err != nil {
		return nil, fmt.Errorf("get deletion targets by aggregate search: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return collectDeletionTargets(rows)
}

func (e *SQLiteEngine) GetDeletionTargetsByMessageIDs(ctx context.Context, ids []int64) ([]DeletionTarget, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return deletionTargetsByMessageIDsChunked(ctx, ids, func(ctx context.Context, ids []int64) ([]deletionTargetRow, error) {
		return e.deletionTargetsForMessageIDChunk(ctx, ids, DeletableSourceTypesSQL)
	})
}

func (e *SQLiteEngine) deletionTargetsForMessageIDChunk(ctx context.Context, ids []int64, sourceTypesSQL string) ([]deletionTargetRow, error) {
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	q := fmt.Sprintf(`
		SELECT m.id, m.source_id, s_gmail.source_type, s_gmail.identifier,
		       m.source_message_id, m.sent_at
		FROM messages m
		JOIN sources s_gmail ON s_gmail.id = m.source_id AND s_gmail.source_type IN `+sourceTypesSQL+`
			WHERE %s AND %s AND `+ArchiveOnlyDeletionTargetGuard+` AND COALESCE(m.source_message_id, '') <> '' AND m.id IN (%s)
	`, store.LiveMessagesWhere("m", true), emailOnlyFilterM, strings.Join(placeholders, ","))
	rows, err := e.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("get deletion targets by message ids: %w", err)
	}
	return collectDeletionTargetRows(rows)
}

// inListChunkSize bounds message-ID queries used by deletion staging and
// search-result enrichment. Explicit selections can exceed SQLite's
// bind-parameter limit (32766 by default); 500 stays under every backend's
// limit.
const inListChunkSize = 500

// SearchByDomains returns messages where any participant (from, to, cc, or bcc)
// belongs to one of the given domains. Uses the shared executeSearchQuery
// path so results carry the same fields as Search/SearchFast (including
// deleted_at, conversation_title, message_type, and labels).
func (e *SQLiteEngine) SearchByDomains(ctx context.Context, domains []string, after, before *time.Time, limit, offset int, sourceIDs []int64) (DomainSearchResult, error) {
	if len(domains) == 0 {
		return DomainSearchResult{}, nil
	}

	// Lower-cased placeholders for case-insensitive domain matching.
	_, pg := e.dialect.(querydialect.PostgreSQL)
	placeholders := make([]string, len(domains))
	args := make([]any, 0, len(domains)+2)
	for i, d := range domains {
		placeholders[i] = "?"
		if !pg {
			placeholders[i] = fmt.Sprintf("?%d", i+1)
		}
		args = append(args, strings.ToLower(d))
	}

	list := strings.Join(placeholders, ", ")
	match := fmt.Sprintf(`LOWER(%s) IN (%s) AND %s`, identityindex.SenderDomainExpr("mr_dom", "p_dom"), list, eligibleSenderAddressSQL("mr_dom", "p_dom"))
	recipients := ` FROM message_recipients mr_dom JOIN participants p_dom ON p_dom.id = mr_dom.participant_id`
	domainFilter := `EXISTS (SELECT 1` + recipients + ` WHERE mr_dom.message_id = m.id AND ` + match + `)`

	conditions := []string{emailOnlyFilterM, store.LiveMessagesWhere("m", true), store.FullMessageWhere("m")}
	conditions, args = appendSourceFilter(conditions, args, "m.", nil, sourceIDs)
	var dates []string
	var dateArgs []any
	if after != nil {
		dates = append(dates, e.dialect.DateComparison("m.sent_at", ">="))
		dateArgs = append(dateArgs, e.dialect.DateParam(*after))
	}
	if before != nil {
		dates = append(dates, e.dialect.DateComparison("m.sent_at", "<"))
		dateArgs = append(dateArgs, e.dialect.DateParam(*before))
	}
	conditions = append(conditions, dates...)
	args = append(args, dateArgs...)

	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}

	conditions, args = e.appendIncomingScope(ctx, conditions, args)
	if !pg {
		// Prefer walking the date range when many messages match.
		// Count each message once, even if several recipients match.
		const messagesPerMatch, maxMatches = 8, 500
		dateFilter := ""
		if len(dates) > 0 {
			dateFilter = " WHERE " + strings.Join(dates, " AND ")
		}
		var inRange int
		if err := e.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM messages m`+dateFilter+` LIMIT ?)`,
			append(dateArgs, maxMatches*messagesPerMatch)...).Scan(&inRange); err != nil {
			return DomainSearchResult{}, fmt.Errorf("count messages in date range: %w", err)
		}
		bound := inRange / messagesPerMatch

		// Match the walk's participant fallback for relays without a domain.
		relayDomain := identityindex.SenderEnvelopeDomainExpr("mr_dom.email_address")
		people := `FROM message_recipients mr_dom
			WHERE (NOT mr_dom.is_relayed OR ` + relayDomain + ` IS NULL)
			AND mr_dom.participant_id IN (
				SELECT p.id FROM participants p WHERE LOWER(p.domain) IN (` + list + `)`
		relays := `FROM message_recipients mr_dom
			WHERE mr_dom.is_relayed AND ` + relayDomain + ` IN (` + list + `)`
		// Only check participant visibility when fetching results.
		var matches int
		if err := e.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT DISTINCT message_id FROM (
			SELECT mr_dom.message_id `+people+`)
			UNION ALL SELECT mr_dom.message_id `+relays+`) LIMIT ?)`,
			slices.Concat(args[:len(domains)], []any{bound + 1})...).Scan(&matches); err != nil {
			return DomainSearchResult{}, fmt.Errorf("count domain matches: %w", err)
		}
		if matches <= bound {
			domainFilter = `m.id IN (SELECT mr_dom.message_id ` + people + `
				AND ` + store.FullParticipantValueWhere("p.id", "'email'", "p.email_address") + `)
				UNION ALL SELECT mr_dom.message_id ` + relays + `)`
		}
	}
	conditions = append([]string{domainFilter}, conditions...)

	// Fetch one row past the page to learn whether another page follows.
	messages, err := e.executeSearchQuery(ctx, conditions, args, "", limit+1, offset, MessageSorting{})
	if err != nil {
		return DomainSearchResult{}, err
	}
	hasMore := len(messages) > limit
	if hasMore {
		messages = messages[:limit]
	}
	return DomainSearchResult{Messages: messages, HasMore: hasMore}, nil
}

// Search performs a Gmail-style search query.
// buildSearchQueryParts builds the WHERE conditions, args, and FTS join
// for a search query. This is shared between Search and SearchFastCount.
// Structured filters use subqueries rather than outer joins, so the only
// optional outer join here is the FTS join (ftsJoin).
func (e *SQLiteEngine) buildSearchQueryParts(ctx context.Context, q *search.Query) (conditions []string, args []any, ftsJoin string) {
	return e.buildSearchQueryPartsWithFTS(ctx, q, "", "")
}

func (e *SQLiteEngine) buildSearchQueryPartsWithFTS(ctx context.Context, q *search.Query, expr, arg string) (conditions []string, args []any, ftsJoin string) {
	conditions, args, ftsJoin = e.buildSearchCriteriaWithFTS(ctx, q, false, expr, arg, q.IncludeCold)
	visibility := searchMessageVisibilityWhere("m", q)
	return append([]string{visibility, store.LexicalMessageWhere("m", q.IncludeCold)}, conditions...), args, ftsJoin
}

func (e *SQLiteEngine) buildSearchCriteria(ctx context.Context, q *search.Query, rowIDs, includeCold bool) (conditions []string, args []any, ftsJoin string) {
	return e.buildSearchCriteriaWithFTS(ctx, q, rowIDs, "", "", includeCold)
}

// Body searches supply a column-scoped expression after checking index readiness.
func (e *SQLiteEngine) buildSearchCriteriaWithFTS(ctx context.Context, q *search.Query, rowIDs bool, expr, arg string, includeCold bool) (conditions []string, args []any, ftsJoin string) {
	if expr == "" && !q.HasOR() && len(q.TextTerms) > 0 && e.hasFTSTable(ctx) {
		expr, arg = e.dialect.BuildFTSTerm(q.TextTerms)
	}
	if expr != "" {
		if arg != "" {
			ftsJoin = e.dialect.FTSJoin()
			args = append(args, arg)
		}
		conditions = append(conditions, expr)
	}
	if q.HasOR() {
		parts, values := store.CombineOR(q, func(branch *search.Query) ([]string, []any) {
			conditions, args, _ := e.buildSearchCriteria(ctx, branch, true, includeCold)
			return conditions, args
		})
		return append(conditions, parts...), append(args, values...), ftsJoin
	}

	// Date range filters use backend-native instant comparisons. PostgreSQL
	// retains typed TIMESTAMPTZ comparisons; SQLite parses both operands so
	// mixed UTC and offset-bearing DATETIME strings compare chronologically.
	dateStart, dateArgStart := len(conditions), len(args)
	if q.AfterDate != nil {
		conditions = append(conditions, e.dialect.DateComparison("m.sent_at", ">="))
		args = append(args, e.dialect.DateParam(*q.AfterDate))
	}
	if q.BeforeDate != nil {
		conditions = append(conditions, e.dialect.DateComparison("m.sent_at", "<"))
		args = append(args, e.dialect.DateParam(*q.BeforeDate))
	}
	senderEligible := senderEligibilityFor(includeCold)
	if len(q.FromAddrs) > 0 && len(conditions) > 0 && e.frequentSenders(ctx, q.FromAddrs, includeCold) &&
		(e.narrowSenderCandidates(ctx, "", conditions[dateStart:], args[dateArgStart:]) ||
			expr != "" && e.narrowSenderCandidates(ctx, ftsJoin, conditions, args)) {
		for _, address := range q.FromAddrs {
			condition, _, senderArgs := search.SenderLookup(address, e.dialect.UnicodeLowerExpression, e.dialect.FoldExpression, "messages", "message_recipients", "participants", "m", senderEligible)
			conditions = append(conditions, condition)
			args = append(args, senderArgs...)
		}
	} else {
		conditions, args = e.appendSQLiteAddressCondition(ctx, conditions, args, q.FromAddrs, "from", false, includeCold)
	}
	// Keep MATCH on the join until the sender probe can stop at its limit.
	if rowIDs && ftsJoin != "" {
		conditions[0] = store.SQLiteFTSRowIDCondition(conditions[0])
		ftsJoin = ""
	}
	conditions, args = e.appendSQLiteAddressCondition(ctx, conditions, args, q.ToAddrs, "to", false, includeCold)
	conditions, args = e.appendSQLiteAddressCondition(ctx, conditions, args, q.CcAddrs, "cc", false, includeCold)
	conditions, args = e.appendSQLiteAddressCondition(ctx, conditions, args, q.BccAddrs, "bcc", false, includeCold)

	// Label filter - case-insensitive substring match using EXISTS
	// so each label term can match a different row in message_labels.
	for _, label := range q.Labels {
		conditions = append(conditions, fmt.Sprintf(`EXISTS (
			SELECT 1 FROM message_labels ml_lbl
			JOIN labels l_lbl ON l_lbl.id = ml_lbl.label_id
			WHERE ml_lbl.message_id = m.id
			  AND %s
		)`, foldedContainsExpression(e.dialect, "l_lbl.name")))
		args = append(args, "%"+escapeSQLiteLike(label)+"%")
	}
	for _, label := range q.ExactLabels {
		conditions = append(conditions, `EXISTS (
			SELECT 1 FROM message_labels ml_lbl
			JOIN labels l_lbl ON l_lbl.id = ml_lbl.label_id
			WHERE ml_lbl.message_id = m.id
			  AND `+exactLabelCondition(e.dialect, "l_lbl.name")+`
		)`)
		args = append(args, label)
	}

	// Subject filter. Use the dialect's Unicode-aware fold on both sides so
	// SQLite and PostgreSQL retain the same case-insensitive substring contract.
	if len(q.SubjectTerms) > 0 {
		for _, term := range q.SubjectTerms {
			conditions = append(conditions, foldedContainsExpression(e.dialect, "m.subject"))
			args = append(args, "%"+escapeSQLiteLike(term)+"%")
		}
	}

	// List-Id filters use literal, case-insensitive substring matching.
	// Keep one predicate per term so repeated list: operators are ANDed.
	for _, listID := range q.ListIDs {
		if strings.TrimSpace(listID) == "" {
			continue
		}
		conditions = append(conditions, metadataContainsExpression(e.dialect, "m.list_id"))
		args = append(args, "%"+escapeSQLiteLike(listID)+"%")
	}
	// account: and received: match the derived account projection.
	if accountConditions, accountArgs := search.AccountConditions(q, "m"); len(accountConditions) > 0 {
		conditions = append(conditions, accountConditions...)
		args = append(args, accountArgs...)
	}
	conditions, args = appendAccountScopeConditions(conditions, args, q.AccountScopes, "m")

	for _, filename := range q.Filenames {
		conditions = append(conditions, "EXISTS (SELECT 1 FROM attachments fa WHERE fa.message_id = m.id AND "+foldedContainsExpression(e.dialect, "fa.filename")+")")
		args = append(args, "%"+escapeSQLiteLike(filename)+"%")
	}

	// message_type: filter (e.g. sms, whatsapp, calendar_event). The store
	// API path (store/api.go) honors q.MessageTypes; the FTS query path must
	// too, or `--mode=fts` search silently ignores message_type scoping for
	// every non-email type.
	if len(q.MessageTypes) > 0 {
		condition, conditionArgs := SQLiteMessageTypeCondition("m", q.MessageTypes)
		if condition != "" {
			conditions = append(conditions, condition)
			args = append(args, conditionArgs...)
		}
	}

	// Has attachment filter
	if q.HasAttachment != nil && *q.HasAttachment {
		conditions = append(conditions, e.dialect.BoolTrueExpr("m.has_attachments"))
	}

	// Size filters
	if q.LargerThan != nil {
		conditions = append(conditions, "m.size_estimate > ?")
		args = append(args, *q.LargerThan)
	}
	if q.SmallerThan != nil {
		conditions = append(conditions, "m.size_estimate < ?")
		args = append(args, *q.SmallerThan)
	}

	if len(q.TextTerms) > 0 && expr == "" {
		// Fall back to LIKE-based search on subject/snippet only.
		// LOWER both sides so PostgreSQL's case-sensitive LIKE
		// returns the same hits as SQLite's ASCII-folded LIKE.
		for _, term := range q.TextTerms {
			likeTerm := "%" + escapeSQLiteLike(term) + "%"
			conditions = append(conditions,
				"(LOWER(m.subject) LIKE LOWER(?) ESCAPE '\\' OR LOWER(m.snippet) LIKE LOWER(?) ESCAPE '\\')")
			args = append(args, likeTerm, likeTerm)
		}
	}

	// Account filter
	conditions, args = appendSourceFilter(conditions, args, "m.", nil, q.AccountIDs)
	conditions, args = appendConversationFilter(
		conditions, args, "m.conversation_id", q.ConversationIDs,
	)

	// Excluded criteria (-word, -op:value).
	conditions, args = e.appendSQLiteExclusionConditions(ctx, conditions, args, q, includeCold)

	return conditions, args, ftsJoin
}

func (e *SQLiteEngine) appendSQLiteExclusionConditions(
	ctx context.Context, conditions []string, args []any, q *search.Query, includeCold bool,
) ([]string, []any) {
	excl := q.Exclude
	if excl.IsEmpty() {
		return conditions, args
	}

	conditions, args = e.appendSQLiteAddressCondition(ctx, conditions, args, excl.FromAddrs, "from", true, includeCold)
	conditions, args = e.appendSQLiteAddressCondition(ctx, conditions, args, excl.ToAddrs, "to", true, includeCold)
	conditions, args = e.appendSQLiteAddressCondition(ctx, conditions, args, excl.CcAddrs, "cc", true, includeCold)
	conditions, args = e.appendSQLiteAddressCondition(ctx, conditions, args, excl.BccAddrs, "bcc", true, includeCold)

	for _, label := range excl.Labels {
		conditions = append(conditions, fmt.Sprintf(`NOT EXISTS (
			SELECT 1 FROM message_labels ml_lbl
			JOIN labels l_lbl ON l_lbl.id = ml_lbl.label_id
			WHERE ml_lbl.message_id = m.id
			  AND %s
		)`, foldedContainsExpression(e.dialect, "l_lbl.name")))
		args = append(args, "%"+escapeSQLiteLike(label)+"%")
	}
	for _, term := range excl.SubjectTerms {
		conditions = append(conditions, "NOT ("+foldedContainsExpression(e.dialect, "m.subject")+")")
		args = append(args, "%"+escapeSQLiteLike(term)+"%")
	}
	for _, listID := range excl.ListIDs {
		if strings.TrimSpace(listID) == "" {
			continue
		}
		conditions = append(conditions, "NOT ("+metadataContainsExpression(e.dialect, "m.list_id")+")")
		args = append(args, "%"+escapeSQLiteLike(listID)+"%")
	}
	if exclAccountConds, exclAccountArgs := search.ExcludedAccountConditions(q, "m"); len(exclAccountConds) > 0 {
		conditions = append(conditions, exclAccountConds...)
		args = append(args, exclAccountArgs...)
	}
	for _, filename := range excl.Filenames {
		conditions = append(conditions, "NOT EXISTS (SELECT 1 FROM attachments fa WHERE fa.message_id = m.id AND "+foldedContainsExpression(e.dialect, "fa.filename")+")")
		args = append(args, "%"+escapeSQLiteLike(filename)+"%")
	}
	if len(excl.MessageTypes) > 0 {
		condition, conditionArgs := SQLiteMessageTypeCondition("m", excl.MessageTypes)
		if condition != "" {
			conditions = append(conditions, "NOT COALESCE("+condition+", FALSE)")
			args = append(args, conditionArgs...)
		}
	}
	if excl.HasAttachment != nil && *excl.HasAttachment {
		conditions = append(conditions, "NOT COALESCE("+e.dialect.BoolTrueExpr("m.has_attachments")+", FALSE)")
	}
	if excl.AfterDate != nil {
		conditions = append(conditions, "(m.sent_at IS NULL OR "+e.dialect.DateComparison("m.sent_at", "<")+")")
		args = append(args, e.dialect.DateParam(*excl.AfterDate))
	}
	if excl.BeforeDate != nil {
		conditions = append(conditions, "(m.sent_at IS NULL OR "+e.dialect.DateComparison("m.sent_at", ">=")+")")
		args = append(args, e.dialect.DateParam(*excl.BeforeDate))
	}
	if excl.LargerThan != nil {
		conditions = append(conditions, "(m.size_estimate IS NULL OR m.size_estimate <= ?)")
		args = append(args, *excl.LargerThan)
	}
	if excl.SmallerThan != nil {
		conditions = append(conditions, "(m.size_estimate IS NULL OR m.size_estimate >= ?)")
		args = append(args, *excl.SmallerThan)
	}
	if len(excl.ConversationIDs) > 0 {
		placeholders := make([]string, len(excl.ConversationIDs))
		for i, id := range excl.ConversationIDs {
			placeholders[i] = "?"
			args = append(args, id)
		}
		conditions = append(conditions, "(m.conversation_id IS NULL OR m.conversation_id NOT IN ("+strings.Join(placeholders, ",")+"))")
	}
	if len(excl.TextTerms) > 0 {
		if e.hasFTSTable(ctx) {
			if expr, exclArgs := e.dialect.BuildFTSExclude(excl.TextTerms); expr != "" {
				conditions = append(conditions, expr)
				args = append(args, exclArgs...)
			}
		} else {
			for _, term := range excl.TextTerms {
				if term == "" {
					continue
				}
				likeTerm := "%" + escapeSQLiteLike(term) + "%"
				conditions = append(conditions,
					"NOT (LOWER(COALESCE(m.subject, '')) LIKE LOWER(?) ESCAPE '\\' OR LOWER(COALESCE(m.snippet, '')) LIKE LOWER(?) ESCAPE '\\')")
				args = append(args, likeTerm, likeTerm)
			}
		}
	}

	return conditions, args
}

const senderCandidateLimit = 2048

// frequentSenders reports whether no from: value is known to match few messages.
// Starting from a rare sender's messages is fast, while counting a common word's
// matches is not. A domain, or a fragment that no index serves, is not counted,
// because its lookup reads every sender row whether the sender is rare or not.
func (e *SQLiteEngine) frequentSenders(ctx context.Context, addresses []string, includeCold bool) bool {
	if _, ok := e.dialect.(querydialect.SQLite); !ok {
		return false
	}
	senderEligible := senderEligibilityFor(includeCold)
	for _, address := range addresses {
		if search.SenderReadsEveryRow(address) {
			continue
		}
		indexed := true
		matching, args := search.SenderMatching(address, e.dialect.UnicodeLowerExpression, e.dialect.FoldExpression, "messages", "message_recipients", "participants", func(fragment string) (recipients, participants string, arg any, ok bool) {
			recipients, participants, arg, indexed = e.senderIndex(ctx)(fragment)
			return recipients, participants, arg, indexed
		}, senderEligible)
		if !indexed {
			continue
		}
		// UNION collects every match before it returns a row, so LIMIT could not stop it.
		matching = strings.ReplaceAll(matching, "UNION", "UNION ALL")
		if hits, limit, err := e.countSenderCandidates(ctx, "SELECT DISTINCT message_id FROM ("+matching+")", args); err != nil || hits < limit {
			return false
		}
	}
	return true
}

// A word and a date range can each be broad but leave few messages in common.
// Keep the sender index when the overlap is large or unknown.
func (e *SQLiteEngine) narrowSenderCandidates(ctx context.Context, ftsJoin string, conditions []string, args []any) bool {
	if len(conditions) == 0 {
		return false
	}
	hits, limit, err := e.countSenderCandidates(ctx, "SELECT 1 FROM messages m "+ftsJoin+" WHERE "+strings.Join(conditions, " AND "), args)
	return err == nil && hits < limit
}

// countSenderCandidates counts a query's rows and stops at the returned limit.
func (e *SQLiteEngine) countSenderCandidates(ctx context.Context, query string, args []any) (hits, limit int, err error) {
	limit = senderCandidateLimit
	if e.senderCandidateLimitOverride > 0 {
		limit = e.senderCandidateLimitOverride
	}
	err = e.QueryRowContext(ctx, "SELECT COUNT(*) FROM ("+query+" LIMIT ?)", append(args, limit)...).Scan(&hits)
	return hits, limit, err
}

// appendSQLiteAddressCondition resolves matching participants first and looks
// messages up by rowid. A correlated EXISTS scans every message for a rare
// address; this semi-join also avoids multiplying result rows.
func (e *SQLiteEngine) appendSQLiteAddressCondition(
	ctx context.Context,
	conditions []string,
	args []any,
	addresses []string,
	recipientType string,
	exclude bool,
	includeCold bool,
) ([]string, []any) {
	if len(addresses) == 0 {
		return conditions, args
	}
	membership := "IN"
	if exclude {
		membership = "NOT IN"
	}
	if recipientType == "from" {
		senderEligible := senderEligibilityFor(includeCold)
		for _, address := range addresses {
			matching, senderArgs := search.SenderMatching(address, e.dialect.UnicodeLowerExpression, e.dialect.FoldExpression, "messages", "message_recipients", "participants", e.senderIndex(ctx), senderEligible)
			conditions = append(conditions, "m.id "+membership+" ("+matching+")")
			args = append(args, senderArgs...)
		}
		return conditions, args
	}
	parts := make([]string, 0, len(addresses))
	matchArgs := make([]any, 0, len(addresses)*2)
	var stored []string
	var storedArgs []any
	missing := search.MissingEmail("participants", "mr_addr.participant_id")
	for _, address := range addresses {
		address = strings.ToLower(address)
		if condition, pattern, ok := search.DottedAddressMatch("p_addr.email_address", address, e.dialect.UnicodeLowerExpression); ok {
			if includeCold {
				parts = append(parts, "("+condition+")")
			} else {
				parts = append(parts, "("+condition+" AND "+store.FullParticipantValueWhere("p_addr.id", "'email'", "p_addr.email_address")+")")
			}
			matchArgs = append(matchArgs, pattern)
			condition, _, _ = search.DottedAddressMatch("TRIM(mr_addr.email_address)", address, e.dialect.UnicodeLowerExpression)
			stored = append(stored, condition)
			storedArgs = append(storedArgs, pattern)
			missing = search.MissingEmailSet("participants", "mr_addr.participant_id")
		} else {
			stored = append(stored, "LOWER(TRIM(mr_addr.email_address)) = ?")
			storedArgs = append(storedArgs, address)
			if includeCold {
				parts = append(parts, `(LOWER(p_addr.email_address) = ? OR p_addr.phone_number = ?)`)
			} else {
				parts = append(parts, `((LOWER(p_addr.email_address) = ? AND `+store.FullParticipantValueWhere("p_addr.id", "'email'", "p_addr.email_address")+
					`) OR (p_addr.phone_number = ? AND `+store.FullParticipantValueWhere("p_addr.id", "'phone'", "p_addr.phone_number")+`))`)
			}
			matchArgs = append(matchArgs, address, address)
		}
	}
	conditions = append(conditions, fmt.Sprintf(`m.id %s (
		SELECT mr_addr.message_id FROM message_recipients mr_addr
		WHERE mr_addr.recipient_type = ?
		  AND mr_addr.participant_id IN (
			SELECT p_addr.id FROM participants p_addr WHERE %s
		  )
		UNION ALL SELECT mr_addr.message_id FROM message_recipients mr_addr
		WHERE mr_addr.recipient_type = ? AND mr_addr.email_address IS NOT NULL AND TRIM(mr_addr.email_address) <> ''
		  AND (%s) AND %s
	)`, membership, strings.Join(parts, " OR "), strings.Join(stored, " OR "), missing))
	args = append(args, recipientType)
	args = append(args, matchArgs...)
	args = append(args, recipientType)
	return conditions, append(args, storedArgs...)
}

func (e *SQLiteEngine) Search(ctx context.Context, q *search.Query, limit, offset int) ([]MessageSummary, error) {
	conditions, args, ftsJoin := e.buildSearchQueryParts(ctx, q)
	var term string
	if q.SortRelevance && len(q.TextTerms) > 0 && !q.HasOR() && ftsJoin == e.dialect.FTSJoin() {
		_, term = e.dialect.BuildFTSTerm(q.TextTerms)
	}
	rank := ""
	if term != "" {
		if _, pg := e.dialect.(querydialect.PostgreSQL); pg {
			_, _, rank, _ = (&store.PostgreSQLDialect{}).FTSSearchClause(false, q.TextTerms)
			args = append([]any{term}, args...)
		} else {
			_, _, rank, _ = (&store.SQLiteDialect{}).FTSSearchClause(false, q.TextTerms)
		}
	}
	if rank == "" {
		if page, ok, err := e.searchNewestFirst(ctx, q, conditions, args, ftsJoin, limit, offset); ok || err != nil {
			return page, err
		}
	}
	conditions, args = e.appendSearchScope(ctx, conditions, args, q)
	return e.executeOrderedSearchQueryWithCold(ctx, conditions, args, ftsJoin, rank, limit, offset, MessageSorting{}, q.IncludeCold)
}

const (
	// 128 messages per wanted result fills pages at about 0.8% recent density.
	// Only try when the full sort would touch at least a window of hits.
	searchWalkWindow     = 128
	searchWalkMaxResults = 1000
)

func (e *SQLiteEngine) searchWalkWindowSize() int {
	if e.searchWalkWindowOverride > 0 {
		return e.searchWalkWindowOverride
	}
	return searchWalkWindow
}

func (e *SQLiteEngine) searchNewestFirst(ctx context.Context, q *search.Query, conditions []string, args []any, ftsJoin string, limit, offset int) ([]MessageSummary, bool, error) {
	// Text-only means visibility, room policy, and the FTS match.
	if ftsJoin == "" || len(conditions) != 3 || q.DeletionScope == search.DeletionScopeDeleted || limit <= 0 || limit+offset <= 0 || limit+offset > searchWalkMaxResults {
		return nil, false, nil
	}
	window := e.searchWalkWindowSize() * (limit + offset)
	var hits int
	if err := e.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM messages_fts WHERE messages_fts MATCH ? LIMIT ?)`, args[0], window).Scan(&hits); err != nil {
		return nil, false, fmt.Errorf("count search hits for newest-first page: %w", err)
	}
	if hits == 0 {
		return nil, true, nil
	}
	if hits < window {
		return nil, false, nil
	}
	// A full page from this date prefix is also the full archive's page.
	// Exclude cutoff ties to keep the prefix within the window bound.
	// The policy condition binds no arguments, so the cutoff argument still
	// precedes the FTS match argument.
	var sentAtIndexExists bool
	if err := e.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = 'idx_messages_sent_at')`).Scan(&sentAtIndexExists); err != nil {
		return nil, false, fmt.Errorf("check sent_at index for newest-first search: %w", err)
	}
	if !sentAtIndexExists {
		return nil, false, nil
	}
	conditions = []string{
		conditions[0],
		conditions[1],
		"m.sent_at > (SELECT sent_at FROM messages ORDER BY sent_at DESC LIMIT 1 OFFSET ?)",
		store.SQLiteFTSRowIDCondition(conditions[2]),
	}
	args = append([]any{window - 1}, args...)
	conditions, args = e.appendSearchScope(ctx, conditions, args, q)
	page, err := e.executeSearchQueryWithCold(ctx, conditions, args, "INDEXED BY idx_messages_sent_at", limit, offset, MessageSorting{}, q.IncludeCold)
	return page, len(page) == limit, err
}

// SearchMessageBodies performs exact body-only full-text search and uses the
// active backend's native tokenizer to attach bounded context to every hit.
func (e *SQLiteEngine) SearchMessageBodies(ctx context.Context, q *search.Query, limit, offset int) (*SearchFastResult, error) {
	conditions, args, ftsJoin, err := e.bodySearchParts(ctx, q)
	if err != nil {
		return nil, err
	}
	results, err := e.executeSearchQueryWithCold(ctx, conditions, args, ftsJoin, limit, offset, MessageSorting{}, q.IncludeCold)
	if err != nil {
		return nil, err
	}
	if err := e.attachMessageBodySearchContexts(ctx, results, q.TextTerms); err != nil {
		return nil, fmt.Errorf("extract message body contexts: %w", err)
	}
	return &SearchFastResult{Messages: results}, nil
}

func (e *SQLiteEngine) attachMessageBodySearchContexts(ctx context.Context, results []MessageSummary, terms []string) error {
	ids := make([]int64, len(results))
	for i := range results {
		ids[i] = results[i].ID
	}
	reader := bodycontext.Reader{Dialect: e.dialect, QueryContext: e.QueryContext}
	return reader.Extract(ctx, ids, terms, func(i int, snippets []string, truncated bool) {
		results[i].BodyContextSnippets = snippets
		results[i].BodyContextSnippetsTruncated = truncated
	})
}

func (e *SQLiteEngine) bodySearchParts(ctx context.Context, q *search.Query) ([]string, []any, string, error) {
	if q == nil || len(q.TextTerms) == 0 {
		return nil, nil, "", errors.New("message body search requires at least one free-text term")
	}
	if err := bodycontext.ValidateQuery(q.TextTerms); err != nil {
		return nil, nil, "", err
	}
	if !e.hasFTSTable(ctx) {
		return nil, nil, "", fmt.Errorf("%w: run 'msgvault rebuild-fts' with an FTS-enabled build", ErrMessageBodySearchUnavailable)
	}
	if readinessSQL := e.dialect.FTSBodySearchReadinessSQL(); readinessSQL != "" {
		var ready bool
		if err := e.QueryRowContext(ctx, readinessSQL).Scan(&ready); err != nil {
			return nil, nil, "", fmt.Errorf("check message body search index readiness: %w", err)
		}
		if !ready {
			return nil, nil, "", fmt.Errorf("%w: run 'msgvault rebuild-fts' or complete the FTS backfill, then retry", bodycontext.ErrIndexStale)
		}
	}

	structured := *q
	structured.TextTerms = nil
	structured.Exclude = q.Exclude.Clone()
	structured.Exclude.TextTerms = nil
	expr, arg := e.dialect.BuildFTSBodyTerm(q.TextTerms)
	conditions, args, ftsJoin := e.buildSearchQueryPartsWithFTS(ctx, &structured, expr, arg)
	conditions, args = appendSourceFilter(conditions, args, "m.", nil, sourcescope.IDs(ctx))
	conditions, args = e.appendSearchScope(ctx, conditions, args, q)
	if len(q.Exclude.TextTerms) > 0 {
		if exclExpr, exclArgs := e.dialect.BuildFTSBodyExclude(q.Exclude.TextTerms); exclExpr != "" {
			conditions = append(conditions, exclExpr)
			args = append(args, exclArgs...)
		}
	}
	return conditions, args, ftsJoin, nil
}

func foldedContainsExpression(d querydialect.Dialect, column string) string {
	return d.FoldExpression("COALESCE("+column+", '')") + ` LIKE ` + d.FoldExpression("?") + ` ESCAPE '\'`
}

// buildMetadataSearchQueryParts builds the metadata-only predicate shared by
// SearchFast and SearchFastCount. Structured operators retain the generic
// Search semantics, while free text is deliberately kept off the composite
// body FTS index.
func metadataContainsExpression(d querydialect.Dialect, column string) string {
	value := d.UnicodeLowerExpression("COALESCE(" + column + ", '')")
	pattern := d.UnicodeLowerExpression("?")
	return fmt.Sprintf(`%s LIKE %s ESCAPE '\'`, value, pattern)
}

func (e *SQLiteEngine) buildMetadataSearchQueryParts(ctx context.Context, q *search.Query) (conditions []string, args []any, ftsJoin string) {
	conditions, args, ftsJoin = e.buildMetadataSearchCriteria(ctx, q, q.IncludeCold)
	return append([]string{store.LiveMessagesWhere("m", q.HideDeleted), store.LexicalMessageWhere("m", q.IncludeCold)}, conditions...), args, ftsJoin
}

func (e *SQLiteEngine) buildMetadataSearchCriteria(ctx context.Context, q *search.Query, includeCold bool) (conditions []string, args []any, ftsJoin string) {
	if q.HasOR() {
		conditions, args := store.CombineOR(q, func(branch *search.Query) ([]string, []any) {
			conditions, args, _ := e.buildMetadataSearchCriteria(ctx, branch, includeCold)
			return conditions, args
		})
		return conditions, args, ""
	}
	structured := *q
	structured.TextTerms = nil
	structured.Exclude = q.Exclude.Clone()
	structured.Exclude.TextTerms = nil
	conditions, args, ftsJoin = e.buildSearchCriteria(ctx, &structured, false, includeCold)

	for _, term := range q.TextTerms {
		cond, termArgs := e.metadataTextMatchCondition(term, includeCold)
		conditions = append(conditions, cond)
		args = append(args, termArgs...)
	}
	for _, term := range q.Exclude.TextTerms {
		cond, termArgs := e.metadataTextMatchCondition(term, includeCold)
		conditions = append(conditions, "NOT "+cond)
		args = append(args, termArgs...)
	}

	return conditions, args, ftsJoin
}

func (e *SQLiteEngine) metadataTextMatchCondition(term string, includeCold bool) (string, []any) {
	pattern := "%" + escapeSQLiteLike(term) + "%"
	contains := foldedContainsExpression
	if _, pg := e.dialect.(querydialect.PostgreSQL); pg {
		contains = metadataContainsExpression
	}
	guard := func(cond, eligible string) string {
		if includeCold {
			return cond
		}
		return "(" + cond + " AND " + eligible + ")"
	}
	cond := fmt.Sprintf(`(
			%s OR
			%s OR
			EXISTS (
				SELECT 1
				FROM message_recipients mr_meta
				JOIN participants p_meta ON p_meta.id = mr_meta.participant_id
				WHERE mr_meta.message_id = m.id
				  AND (
					%s OR
					%s OR
					%s OR
					%s OR
					(mr_meta.is_relayed AND %s)
				  )
			) OR
			EXISTS (
				SELECT 1
				FROM participants p_direct_meta
				WHERE p_direct_meta.id = m.sender_id
				  AND (
					%s OR
					%s OR
					%s
				  )
			)
		)`,
		contains(e.dialect, "m.subject"),
		contains(e.dialect, "m.snippet"),
		guard(contains(e.dialect, "p_meta.email_address"), store.FullParticipantValueWhere("p_meta.id", "'email'", "p_meta.email_address")),
		guard(contains(e.dialect, "p_meta.display_name"), store.FullParticipantNameWhere("p_meta.id", "p_meta.display_name")),
		guard(contains(e.dialect, "p_meta.phone_number"), store.FullParticipantValueWhere("p_meta.id", "'phone'", "p_meta.phone_number")),
		guard(contains(e.dialect, "mr_meta.display_name"), store.FullParticipantNameWhere("p_meta.id", "mr_meta.display_name")),
		contains(e.dialect, "mr_meta.email_address"),
		guard(contains(e.dialect, "p_direct_meta.email_address"), store.FullParticipantValueWhere("p_direct_meta.id", "'email'", "p_direct_meta.email_address")),
		guard(contains(e.dialect, "p_direct_meta.display_name"), store.FullParticipantNameWhere("p_direct_meta.id", "p_direct_meta.display_name")),
		guard(contains(e.dialect, "p_direct_meta.phone_number"), store.FullParticipantValueWhere("p_direct_meta.id", "'phone'", "p_direct_meta.phone_number")),
	)
	args := make([]any, 10)
	for i := range args {
		args[i] = pattern
	}
	return cond, args
}

// buildFilteredMetadataSearchQueryParts keeps view filters as exact,
// independent predicates while user-entered operators retain their fuzzy
// search semantics. DuckDB uses the same composition for visible fast results.
func (e *SQLiteEngine) buildFilteredMetadataSearchQueryParts(
	ctx context.Context, q *search.Query, filter MessageFilter,
) ([]string, []any, string) {
	filter.includeCold = q.IncludeCold
	conditions, args, ftsJoin := e.buildMetadataSearchQueryParts(ctx, q)
	if len(q.TextTerms) > 0 && !metadataSearchScoped(q, filter) && e.hasMetadataFTS(ctx) {
		for _, term := range q.TextTerms {
			if candidate, ok := metadataTermCandidate(term); ok {
				conditions = append(conditions, metadataCandidateSQL)
				args = append(args, candidate, candidate, candidate, candidate)
			}
		}
	}
	_, filterConditions, filterArgs := e.buildFilterJoinsAndConditions(filter)
	conditions = append(filterConditions, conditions...)
	args = append(filterArgs, args...)
	return conditions, args, ftsJoin
}

// buildFilteredDeepSearchQueryParts keeps view filters as exact, independent
// predicates while user-entered operators retain their search semantics.
// Deletion resolution uses this same composition so Deep results and
// uppercase-D stage the same visible population.
func (e *SQLiteEngine) buildFilteredDeepSearchQueryParts(
	ctx context.Context, searchQuery *search.Query, filter MessageFilter,
) ([]string, []any, string) {
	filter = filter.Clone()
	filter.includeCold = searchQuery.IncludeCold
	filter.Pagination = Pagination{}
	_, filterConditions, filterArgs := e.buildFilterJoinsAndConditions(filter)
	searchConditions, searchArgs, searchJoin := e.buildSearchQueryParts(ctx, searchQuery)
	searchConditions = append(filterConditions, searchConditions...)
	searchArgs = append(filterArgs, searchArgs...)
	return searchConditions, searchArgs, searchJoin
}

// SearchDeep runs body-aware search within the complete view filter.
func (e *SQLiteEngine) SearchDeep(
	ctx context.Context, searchQuery *search.Query, filter MessageFilter, limit, offset int,
) ([]MessageSummary, error) {
	conditions, args, ftsJoin := e.buildFilteredDeepSearchQueryParts(ctx, searchQuery, filter)
	conditions, args = e.appendSearchScope(ctx, conditions, args, searchQuery)
	return e.executeSearchQueryWithCold(ctx, conditions, args, ftsJoin, limit, offset, MessageSorting{}, searchQuery.IncludeCold)
}

// SearchDeepWithStats builds the body-aware predicate once and reuses it for
// messages, count, and stats so all three describe the same filtered set.
func (e *SQLiteEngine) SearchDeepWithStats(
	ctx context.Context, searchQuery *search.Query, filter MessageFilter, limit, offset int,
) (*SearchFastResult, error) {
	conditions, args, ftsJoin := e.buildFilteredDeepSearchQueryParts(ctx, searchQuery, filter)
	conditions, args = e.appendSearchScope(ctx, conditions, args, searchQuery)
	var (
		results  []MessageSummary
		count    int64
		countErr error
		stats    *TotalStats
	)
	if err := store.RunIndependentReads(ctx, e.db,
		func(ctx context.Context) error {
			var err error
			results, err = e.executeSearchQueryWithCold(ctx, conditions, args, ftsJoin, limit, offset, filter.Sorting, searchQuery.IncludeCold)
			return err
		},
		func(ctx context.Context) error {
			count, countErr = e.executeSearchCount(ctx, conditions, args, ftsJoin)
			return nil
		},
		func(ctx context.Context) error {
			stats, _ = e.getSearchMatchStats(ctx, conditions, args, ftsJoin)
			return nil
		},
	); err != nil {
		return nil, err
	}
	if countErr != nil {
		log.Printf("warning: deep search count failed (using -1): %v", countErr)
		count = -1
	}

	return &SearchFastResult{Messages: results, TotalCount: count, Stats: stats}, nil
}

func (e *SQLiteEngine) fastSearchParts(ctx context.Context, q *search.Query, filter MessageFilter) ([]string, []any, string) {
	conditions, args, ftsJoin := e.buildFilteredMetadataSearchQueryParts(ctx, q, filter)
	conditions, args = appendSourceFilter(conditions, args, "m.", nil, sourcescope.IDs(ctx))
	conditions, args = e.appendSearchScope(ctx, conditions, args, q)
	return conditions, args, ftsJoin
}

// SearchFast searches message metadata and merges MessageFilter context into
// the query (drill-down filters, hide-deleted, etc.).
func (e *SQLiteEngine) SearchFast(ctx context.Context, q *search.Query, filter MessageFilter, limit, offset int) ([]MessageSummary, error) {
	conditions, args, ftsJoin := e.fastSearchParts(ctx, q, filter)
	return e.executeSearchQueryWithCold(ctx, conditions, args, ftsJoin, limit, offset, MessageSorting{}, q.IncludeCold)
}

func messageOrderBy(sorting MessageSorting) (string, error) {
	var orderBy string
	switch sorting.Field {
	case MessageSortByDate:
		orderBy = "m.sent_at"
	case MessageSortBySize:
		orderBy = "COALESCE(m.size_estimate, 0)"
	case MessageSortBySubject:
		orderBy = "COALESCE(m.subject, '')"
	default:
		return "", fmt.Errorf("unsupported message sort field: %d", sorting.Field)
	}
	if sorting.Direction == SortDesc {
		orderBy += " DESC NULLS LAST"
	} else {
		orderBy += " ASC"
	}
	// Stable tiebreaker on the PK so pagination is deterministic when the
	// primary sort field ties (e.g. identical sent_at). m.id is non-null
	// and unique, mirroring GetDeletionTargetsByFilter's ORDER BY ... , m.id DESC.
	orderBy += ", m.id DESC"
	return orderBy, nil
}

// executeSearchQuery returns paginated MessageSummary results from conditions
// and joins or an index hint that follow messages m. Shared by Search and SearchFast.
func (e *SQLiteEngine) executeSearchQuery(ctx context.Context, conditions []string, args []any, pageSource string, limit, offset int, sorting MessageSorting) ([]MessageSummary, error) {
	return e.executeOrderedSearchQueryWithCold(ctx, conditions, args, pageSource, "", limit, offset, sorting, false)
}

func (e *SQLiteEngine) executeSearchQueryWithCold(ctx context.Context, conditions []string, args []any, pageSource string, limit, offset int, sorting MessageSorting, includeCold bool) ([]MessageSummary, error) {
	return e.executeOrderedSearchQueryWithCold(ctx, conditions, args, pageSource, "", limit, offset, sorting, includeCold)
}

func (e *SQLiteEngine) executeOrderedSearchQueryWithCold(ctx context.Context, conditions []string, args []any, pageSource, rank string, limit, offset int, sorting MessageSorting, includeCold bool) ([]MessageSummary, error) {
	if limit == 0 {
		limit = 100
	}

	whereClause := strings.Join(conditions, " AND ")
	if whereClause == "" {
		whereClause = "1=1"
	}

	// Choose the page before joining display details. The sender join selects
	// one row per message, preserving the page's size and order.
	order, err := messageOrderBy(sorting)
	if err != nil {
		return nil, err
	}
	var page string
	if rank == "" {
		page, args = e.pageIDs(pageSource, whereClause, order, args, limit, offset)
	} else {
		page = "SELECT m.id, " + rank + " AS score FROM messages m " + pageSource + " WHERE " + whereClause + " ORDER BY score, " + order + " LIMIT ? OFFSET ?"
		args = append(args, limit, offset)
		order = "page.score, " + order
	}
	query := searchPageSQL(page, order, includeCold)

	rows, err := e.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("search messages: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var results []MessageSummary
	for rows.Next() {
		var msg MessageSummary
		var sentAt sql.NullTime
		var deletedAt sql.NullTime
		if err := rows.Scan(
			&msg.ID,
			&msg.SourceID,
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

	// Fetch labels for results
	if len(results) > 0 {
		if err := e.fetchLabelsForMessages(ctx, results); err != nil {
			return nil, fmt.Errorf("fetch labels: %w", err)
		}
	}

	return results, nil
}

const newestFirstOrder = "m.sent_at DESC NULLS LAST, m.id DESC"

// pageIDs selects one page of message IDs in orderBy order. PostgreSQL's
// descending indexes put NULLs first, so its newest-first page reads dated and
// undated messages separately and sorts at most one page of each.
func (e *SQLiteEngine) pageIDs(joins, where, orderBy string, args []any, limit, offset int) (string, []any) {
	if _, pg := e.dialect.(querydialect.PostgreSQL); pg && orderBy == newestFirstOrder {
		return fmt.Sprintf(`WITH candidates AS NOT MATERIALIZED (
			SELECT m.id, m.sent_at FROM messages m %s WHERE %s
		)
		SELECT id FROM (
			(SELECT id, sent_at FROM candidates WHERE sent_at IS NOT NULL
			 ORDER BY sent_at DESC, id DESC LIMIT (?::bigint + ?::bigint))
			UNION ALL
			(SELECT id, sent_at FROM candidates WHERE sent_at IS NULL
			 ORDER BY id DESC LIMIT (?::bigint + ?::bigint))
		) page ORDER BY sent_at DESC NULLS LAST, id DESC LIMIT ? OFFSET ?`, joins, where), append(args, limit, offset, limit, offset, limit, offset)
	}
	return fmt.Sprintf(`SELECT m.id FROM messages m
		%s WHERE %s ORDER BY %s LIMIT ? OFFSET ?`, joins, where, orderBy), append(args, limit, offset)
}

// searchPageSQL loads sender and conversation details for one page of IDs.
func searchPageSQL(page, order string, includeCold bool) string {
	emailExpr := eligibleSenderEmailExpr("p_sender")
	nameExpr := eligibleRecipientNameExpr("mr_from", "p_sender")
	phoneExpr := eligibleParticipantPhoneExpr("p_sender")
	if includeCold {
		emailExpr = rawSenderEmailExpr("p_sender")
		nameExpr = rawRecipientNameExpr("mr_from", "p_sender")
		phoneExpr = rawParticipantPhoneExpr("p_sender")
	}
	return fmt.Sprintf(`
		SELECT
			m.id,
			m.source_id,
			m.source_message_id,
			m.conversation_id,
			COALESCE(conv.source_conversation_id, ''),
			COALESCE(m.subject, ''),
			COALESCE(m.snippet, ''),
			%s,
			%s,
			%s,
			m.sent_at,
			COALESCE(m.size_estimate, 0),
			m.has_attachments,
			m.hidden_text_present,
			m.attachment_count,
			m.deleted_from_source_at,
			COALESCE(m.message_type, ''),
			COALESCE(conv.title, '')
		FROM (%s) page
		JOIN messages m ON m.id = page.id
		%s
		LEFT JOIN conversations conv ON conv.id = m.conversation_id
		ORDER BY %s
	`, emailExpr, nameExpr, phoneExpr, page, sqliteSenderJoin, order)
}

// MergeFilterIntoQuery combines a MessageFilter context with a search.Query.
// Most context filters are appended to existing query filters.
// For OR queries, drill-down fields land on the parent and AND with each alternative.
//
// Recipient addresses use OR within their dimension. Labels and from: values
// use per-term requirements. MessageType and date
// filters are scoped intersections so an in-view search cannot widen outside
// the current drill-down context.
func MergeFilterIntoQuery(q *search.Query, filter MessageFilter) *search.Query {
	// Copy all fields from original query (preserves any future non-slice fields)
	merged := *q

	// Deep copy slices to avoid mutating original (shallow copy + append can
	// mutate if original slice has spare capacity)
	merged.TextTerms = append([]string(nil), q.TextTerms...)
	merged.FromAddrs = append([]string(nil), q.FromAddrs...)
	merged.ToAddrs = append([]string(nil), q.ToAddrs...)
	merged.CcAddrs = append([]string(nil), q.CcAddrs...)
	merged.BccAddrs = append([]string(nil), q.BccAddrs...)
	merged.SubjectTerms = append([]string(nil), q.SubjectTerms...)
	merged.Labels = append([]string(nil), q.Labels...)
	merged.ExactLabels = append([]string(nil), q.ExactLabels...)
	merged.Filenames = append([]string(nil), q.Filenames...)
	merged.ListIDs = append([]string(nil), q.ListIDs...)
	merged.AccountAddrs = append([]string(nil), q.AccountAddrs...)
	merged.ReceivedAddrs = append([]string(nil), q.ReceivedAddrs...)
	merged.Exclude = q.Exclude.Clone()
	merged.AccountScopes = append(search.CloneAccountScopes(q.AccountScopes), search.CloneAccountScopes(filter.AccountScopes)...)
	merged.MessageTypes = append([]string(nil), q.MessageTypes...)
	if q.ConversationIDs != nil {
		merged.ConversationIDs = make([]int64, len(q.ConversationIDs))
		copy(merged.ConversationIDs, q.ConversationIDs)
	}
	// Deep-copy AccountIDs alongside the other slices so the merged
	// query never aliases the original's slice header. Filter overrides
	// below replace the deep-copied slice when set.
	merged.AccountIDs = append([]int64(nil), q.AccountIDs...)

	// Account filter - always apply if set. Multi-source SourceIDs takes
	// precedence over single SourceID, matching appendSourceFilter
	// semantics elsewhere in the package: a non-nil but empty SourceIDs
	// slice is "match nothing" (the caller explicitly scoped to no
	// sources) and must clear any AccountIDs the original query carried.
	// Allocate a fresh slice (not append-from-nil, which would collapse
	// an explicit empty back to nil and lose the match-nothing signal).
	if filter.SourceIDs != nil {
		merged.AccountIDs = make([]int64, len(filter.SourceIDs))
		copy(merged.AccountIDs, filter.SourceIDs)
	} else if filter.SourceID != nil {
		merged.AccountIDs = []int64{*filter.SourceID}
	}
	if filter.ConversationID != nil {
		if q.ConversationIDs == nil {
			merged.ConversationIDs = []int64{*filter.ConversationID}
		} else {
			merged.ConversationIDs = make([]int64, 0, 1)
			for _, conversationID := range q.ConversationIDs {
				if conversationID == *filter.ConversationID {
					merged.ConversationIDs = append(
						merged.ConversationIDs, conversationID,
					)
					break
				}
			}
		}
	}

	// Recipient filter - append to existing to: filters
	if filter.Recipient != "" {
		merged.ToAddrs = append(merged.ToAddrs, filter.Recipient)
	}

	// Label filter - the view selected one label, so keep it exact rather
	// than turning it into a typed label: substring filter.
	if filter.Label != "" {
		merged.ExactLabels = append(merged.ExactLabels, filter.Label)
	}

	// message_type filter - scope FTS search to the drill-down context's
	// type (e.g. Texts mode → sms/mms). Without this, SearchFast within a
	// type-scoped view would silently widen back to all message types.
	if filter.MessageType != "" {
		messageTypes, noMatches := ScopedMessageTypes(merged.MessageTypes, filter.MessageType)
		merged.MessageTypes = messageTypes
		if noMatches {
			merged.AccountIDs = []int64{}
		}
	}

	// Attachment filter - set if context requires attachments
	if filter.WithAttachmentsOnly {
		hasAttachment := true
		merged.HasAttachment = &hasAttachment
	}

	// Hide-deleted filter
	if filter.HideDeletedFromSource {
		merged.HideDeleted = true
	}

	// Date range filters — intersect (take the stricter bound) so
	// a user-supplied after:/before: cannot widen beyond the current
	// drill-down context.
	if filter.After != nil {
		if merged.AfterDate == nil || filter.After.After(*merged.AfterDate) {
			merged.AfterDate = filter.After
		}
	}
	if filter.Before != nil {
		if merged.BeforeDate == nil || filter.Before.Before(*merged.BeforeDate) {
			merged.BeforeDate = filter.Before
		}
	}

	// TimeRange.Period can be converted to date bounds. A period
	// like "2024" → [2024-01-01, 2025-01-01), "2024-03" →
	// [2024-03-01, 2024-04-01), "2024-03-15" → [2024-03-15, 2024-03-16).
	if filter.TimeRange.Period != "" {
		if after, before, ok := ParseTimePeriodBounds(
			filter.TimeRange.Period,
		); ok {
			if merged.AfterDate == nil ||
				after.After(*merged.AfterDate) {
				merged.AfterDate = &after
			}
			if merged.BeforeDate == nil ||
				before.Before(*merged.BeforeDate) {
				merged.BeforeDate = &before
			}
		}
	}

	// Note: Sender, SenderName, Domain, RecipientName, ListID, and
	// EmptyValueTargets cannot be represented in search.Query.
	// ListID scopes must use an exact-capable engine path rather than
	// being translated to the substring list: search operator.
	// and are not merged. Deep search within those drill-down
	// contexts will not be scoped to the current view.

	return &merged
}

// ParseTimePeriodBounds converts a calendar period string to half-open date
// bounds [after, before). Returns ok=false if the format is unrecognized.
func ParseTimePeriodBounds(period string) (after, before time.Time, ok bool) {
	switch len(period) {
	case 4: // "2024" → year
		t, err := time.Parse("2006", period)
		if err != nil {
			return time.Time{}, time.Time{}, false
		}
		return t, t.AddDate(1, 0, 0), true
	case 7: // "2024-03" → month
		t, err := time.Parse("2006-01", period)
		if err != nil {
			return time.Time{}, time.Time{}, false
		}
		return t, t.AddDate(0, 1, 0), true
	case 10: // "2024-03-15" → day
		t, err := time.Parse("2006-01-02", period)
		if err != nil {
			return time.Time{}, time.Time{}, false
		}
		return t, t.AddDate(0, 0, 1), true
	default:
		return time.Time{}, time.Time{}, false
	}
}

// SearchFastCount returns the total count of messages matching a search query.
// Uses the same query logic as SearchFast to ensure consistent counts.
func (e *SQLiteEngine) SearchFastCount(ctx context.Context, q *search.Query, filter MessageFilter) (int64, error) {
	conditions, args, ftsJoin := e.fastSearchParts(ctx, q, filter)
	return e.executeSearchCount(ctx, conditions, args, ftsJoin)
}

func (e *SQLiteEngine) executeSearchCount(ctx context.Context, conditions []string, args []any, ftsJoin string) (int64, error) {
	whereClause := strings.Join(conditions, " AND ")
	if whereClause == "" {
		whereClause = "1=1"
	}

	query := fmt.Sprintf(`
		SELECT COUNT(DISTINCT m.id)
		FROM messages m
		%s
		WHERE %s
	`, ftsJoin, whereClause)

	var count int64
	if err := e.QueryRowContext(ctx, query, args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("search fast count: %w", err)
	}
	return count, nil
}

// getSearchMatchStats computes every aggregate from one matching-message
// predicate. SearchFast supplies its metadata-only predicate; search-scoped
// GetTotalStats supplies its composite predicate, including body FTS matches.
func (e *SQLiteEngine) getSearchMatchStats(ctx context.Context, conditions []string, args []any, ftsJoin string) (*TotalStats, error) {
	whereClause := strings.Join(conditions, " AND ")
	if whereClause == "" {
		whereClause = "1=1"
	}

	searchMatches := fmt.Sprintf(`
		SELECT
			m.id,
			m.source_id,
			m.deleted_from_source_at,
			COALESCE(m.size_estimate, 0) AS size_estimate
		FROM messages m
		%s
		WHERE %s
	`, ftsJoin, whereClause)

	stats := &TotalStats{}
	messageStatsQuery := fmt.Sprintf(`
		WITH search_matches AS (%s)
		SELECT
			COUNT(*),
			COALESCE(SUM(CASE WHEN deleted_from_source_at IS NULL THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN deleted_from_source_at IS NOT NULL THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(size_estimate), 0),
			COUNT(DISTINCT source_id)
		FROM search_matches
	`, searchMatches)
	attachmentStatsQuery := fmt.Sprintf(`
		WITH search_matches AS (%s)
		SELECT COUNT(*), COALESCE(SUM(a.size), 0)
		FROM attachments a
		JOIN search_matches sm ON sm.id = a.message_id
	`, searchMatches)
	labelStatsQuery := fmt.Sprintf(`
		WITH search_matches AS (%s)
		SELECT COUNT(DISTINCT `+e.dialect.UnicodeLowerExpression("l.name")+`)
		FROM labels l
		JOIN message_labels ml ON ml.label_id = l.id
		JOIN search_matches sm ON sm.id = ml.message_id
	`, searchMatches)
	if err := store.RunIndependentReads(ctx, e.db,
		func(ctx context.Context) error {
			if err := e.QueryRowContext(ctx, messageStatsQuery, args...).Scan(
				&stats.MessageCount,
				&stats.ActiveMessageCount,
				&stats.SourceDeletedMessageCount,
				&stats.TotalSize,
				&stats.AccountCount,
			); err != nil {
				return fmt.Errorf("search match message stats: %w", err)
			}
			return nil
		},
		func(ctx context.Context) error {
			if err := e.QueryRowContext(ctx, attachmentStatsQuery, args...).Scan(
				&stats.AttachmentCount,
				&stats.AttachmentSize,
			); err != nil {
				return fmt.Errorf("search match attachment stats: %w", err)
			}
			return nil
		},
		func(ctx context.Context) error {
			if err := e.QueryRowContext(ctx, labelStatsQuery, args...).Scan(&stats.LabelCount); err != nil {
				return fmt.Errorf("search match label stats: %w", err)
			}
			return nil
		},
	); err != nil {
		return nil, err
	}

	return stats, nil
}

// SearchFastWithStats builds the metadata-only predicate once and reuses it
// for messages, count, and requested stats. ViewNoStats skips aggregates.
func (e *SQLiteEngine) SearchFastWithStats(ctx context.Context, q *search.Query, queryStr string,
	filter MessageFilter, statsGroupBy ViewType, limit, offset int) (*SearchFastResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	conditions, args, ftsJoin := e.fastSearchParts(ctx, q, filter)
	var (
		results  []MessageSummary
		count    int64
		countErr error
		stats    *TotalStats
	)
	reads := []func(context.Context) error{
		// Best-effort count and stats; cancellation is checked after the reads.
		func(ctx context.Context) error {
			count, countErr = e.executeSearchCount(ctx, conditions, args, ftsJoin)
			return nil
		},
	}
	if limit != 0 {
		reads = append(reads, func(ctx context.Context) error {
			var err error
			results, err = e.executeSearchQueryWithCold(ctx, conditions, args, ftsJoin, limit, offset, filter.Sorting, q.IncludeCold)
			return err
		})
	}
	if statsGroupBy != ViewNoStats {
		reads = append(reads, func(ctx context.Context) error {
			stats, _ = e.getSearchMatchStats(ctx, conditions, args, ftsJoin)
			return nil
		})
	}
	if err := store.RunIndependentReads(ctx, e.db, reads...); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if countErr != nil {
		log.Printf("warning: search count failed (using -1): %v", countErr)
		count = -1
	}
	return &SearchFastResult{Messages: results, TotalCount: count, Stats: stats}, nil
}

// DB identifies the archive connection pool for live read snapshots.
func (e *SQLiteEngine) DB() *sql.DB { return e.db }

// Dialect supplies SQL expressions for live entry filters.
func (e *SQLiteEngine) Dialect() querydialect.Dialect { return e.dialect }
