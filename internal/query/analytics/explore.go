package analytics

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/parquetviews"
	"go.kenn.io/msgvault/internal/search"
)

// sqlSortDirections maps validated request sort directions to fixed SQL
// keywords. ORDER BY fragments must interpolate these literal values — never
// the request string itself — so request-provided text cannot reach SQL.
var sqlSortDirections = map[string]string{
	query.SortDirectionAsc:  "ASC",
	query.SortDirectionDesc: "DESC",
}

const defaultExploreLimit = 100
const maxExploreLimit = 1000
const maxExploreEntryLimit = 5000

type explorePage struct {
	limit    int
	response query.ExploreResponse
}

// The API fills in draft, identity, and calendar fields on each request.
func copyExplorePage(response query.ExploreResponse, limit int) *query.ExploreResponse {
	response.Rows = slices.Clone(response.Rows[:min(limit, len(response.Rows))])
	return &response
}

// Explore projects the committed analytical cache into modality-neutral row
// units. It never consults the transactional database.
func (e *Engine) Explore(ctx context.Context, request query.ExploreRequest) (*query.ExploreResponse, error) {
	if e.AnalyticsDir() == "" {
		return nil, &cachepub.CacheUnavailableError{Readiness: cachepub.CacheAbsent}
	}
	release, err := e.AcquireQuerySlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	searchProvenance, err := validateExploreRequest(request)
	if err != nil {
		return nil, err
	}

	state, err := cachepub.ReadCacheSyncState(e.AnalyticsDir())
	if err != nil {
		return nil, fmt.Errorf("read committed cache state: %w", err)
	}
	// Participant filters carry canonical "People" group-row keys, so they
	// widen across the whole identity cluster before rendering conditions —
	// see expandParticipantFilterClusters.
	request, err = e.expandParticipantFilterClusters(ctx, request)
	if err != nil {
		return nil, err
	}
	conditions, conditionArgs := e.exploreConditions(request)
	if err := e.collectScopeCounts(ctx, request, conditions, conditionArgs); err != nil {
		return nil, err
	}
	candidateRankExpression, candidateRankArgs := buildExploreCandidateRank(request.Search)
	limit := request.Page.Limit
	if limit == 0 {
		limit = defaultExploreLimit
	}
	fastPath := !e.exploreFastPathDisabled
	firstPage := fastPath && conditions == "true" && request.Search.Mode == query.SearchNone &&
		request.Page.Offset == 0 && len(request.Sort) == 1 && request.Sort[0].Direction == query.SortDirectionDesc
	if firstPage {
		page := e.firstPage.Load()
		if page != nil && page.response.CacheRevision == state.Revision() && page.limit >= limit {
			return copyExplorePage(page.response, limit), nil
		}
	}
	countArgs := append(append([]any{}, conditionArgs...), candidateRankArgs...)
	args := append(append([]any{}, countArgs...), limit, request.Page.Offset)
	var queryText string
	if fastPath {
		shareFilteredPopulation := len(request.Context.Domains) > 0 || len(request.Context.ParticipantIDs) > 0 || len(request.Context.AdditionalParticipantGroups) > 0
		for _, group := range request.Context.AdditionalDomainGroups {
			if len(group) > 0 {
				shareFilteredPopulation = true
				break
			}
		}
		queryText = buildExploreFastListingSQL(conditions, candidateRankExpression,
			parquetviews.QuotePath(e.ParquetPath(parquetviews.DatasetParticipantClusters)), parquetviews.QuotePath(e.ParquetPath(parquetviews.DatasetOwnerParticipants)), shareFilteredPopulation,
			exploreEntryOrder(request, "", "occurred_at"))
		if !shareFilteredPopulation {
			args = append(args, conditionArgs...) // membership rescan
			args = append(args, conditionArgs...) // total-count scan
		}
	} else {
		queryText = buildExploreSQL(conditions, candidateRankExpression,
			parquetviews.QuotePath(e.ParquetPath(parquetviews.DatasetParticipantClusters)), parquetviews.QuotePath(e.ParquetPath(parquetviews.DatasetOwnerParticipants)), exploreEntryOrder(request, "", "occurred_at"))
	}

	rows, err := e.DB().QueryContext(ctx, withCounterpartLabel(queryText, exploreEntryOrder(request, "page_rows.", "occurred_at")), args...)
	if err != nil {
		return nil, fmt.Errorf("explore analytical entries: %w", err)
	}
	defer func() { _ = rows.Close() }()

	response := &query.ExploreResponse{
		Rows:             make([]query.EntryRow, 0),
		CacheRevision:    state.Revision(),
		SearchProvenance: searchProvenance,
	}
	if err := scanExploreRows(rows, response); err != nil {
		return nil, err
	}

	if len(response.Rows) == 0 && request.Page.Offset > 0 {
		countSQL := buildExploreCountSQL(conditions, candidateRankExpression)
		if fastPath {
			countSQL = buildExploreFastCountSQL(conditions, candidateRankExpression)
		}
		if err := e.DB().QueryRowContext(ctx, countSQL, countArgs...).Scan(&response.TotalCount); err != nil {
			return nil, fmt.Errorf("count analytical entries beyond page: %w", err)
		}
	}
	if firstPage {
		e.firstPage.Store(&explorePage{limit: limit, response: *response})
		return copyExplorePage(*response, limit), nil
	}
	return response, nil
}

const (
	defaultExploreCoverageBatchSize = 256
	maxExploreCoverageBatchSize     = 512
)

// ExploreCoverage resolves the exact live message-ID population of the
// committed analytical context in one streamed query. It counts the
// population set-wise and invokes visit with bounded, strictly ascending
// batches so callers can intersect the population with a vector index
// without paging the archive. It deliberately does not aggregate chat
// messages into row units: each message is independently eligible for an
// embedding. A visit error aborts the scan and is returned verbatim.
func (e *Engine) ExploreCoverage(
	ctx context.Context,
	request query.ExploreCoverageRequest,
	visit func(messageIDs []int64) error,
) (*query.ExploreCoverageResult, error) {
	if e.AnalyticsDir() == "" {
		return nil, &cachepub.CacheUnavailableError{Readiness: cachepub.CacheAbsent}
	}
	release, err := e.AcquireQuerySlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if request.Context.Deletion != query.DeletionAny &&
		request.Context.Deletion != query.DeletionActive &&
		request.Context.Deletion != query.DeletionDeleted {
		return nil, fmt.Errorf("%w: unknown deletion filter %q", query.ErrInvalidExploreRequest, request.Context.Deletion)
	}
	batchSize := request.BatchSize
	if batchSize == 0 {
		batchSize = defaultExploreCoverageBatchSize
	}
	if batchSize < 1 || batchSize > maxExploreCoverageBatchSize {
		return nil, fmt.Errorf("%w: coverage batch size must be between 1 and %d", query.ErrInvalidExploreRequest, maxExploreCoverageBatchSize)
	}
	state, err := cachepub.ReadCacheSyncState(e.AnalyticsDir())
	if err != nil {
		return nil, fmt.Errorf("read committed cache state: %w", err)
	}
	// Widen any participant filter across its identity cluster before rendering
	// conditions so the coverage population matches Explore's set for the same
	// filter — see expandParticipantFilterClusters.
	explore, err := e.expandParticipantFilterClusters(ctx, query.ExploreRequest{Context: request.Context})
	if err != nil {
		return nil, err
	}
	conditions, args := e.exploreConditions(explore)
	conditions += " AND NOT internally_deleted AND NOT deleted_from_source"
	// DuckDB may return ORDER BY message_id as separately sorted runs when the
	// parallel scan/sort runs with preserve_insertion_order=false, so the
	// streamed rows cannot be trusted to be globally ascending. Buffer the
	// population (one int64 per eligible message, ~3 MB for 400k messages) and
	// sort it here so the ascending-batch contract is independent of engine
	// output order.
	rows, err := e.DB().QueryContext(ctx,
		"SELECT message_id FROM analytical_entries WHERE "+conditions, args...)
	if err != nil {
		return nil, fmt.Errorf("resolve analytical coverage context: %w", err)
	}
	defer func() { _ = rows.Close() }()
	ids := make([]int64, 0)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan analytical coverage message: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate analytical coverage messages: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ids, err = sortedExploreCoverageIDs(ids)
	if err != nil {
		return nil, err
	}
	result := &query.ExploreCoverageResult{
		CacheRevision: state.Revision(),
		EligibleCount: int64(len(ids)),
	}
	if err := visitExploreCoverageBatches(ctx, ids, batchSize, visit); err != nil {
		return nil, err
	}
	return result, nil
}

// sortedExploreCoverageIDs sorts a complete coverage population ascending and
// rejects duplicate IDs instead of silently deduplicating them.
func sortedExploreCoverageIDs(ids []int64) ([]int64, error) {
	slices.Sort(ids)
	for i := 1; i < len(ids); i++ {
		if ids[i] == ids[i-1] {
			return nil, fmt.Errorf("analytical coverage scan returned duplicate message %d", ids[i])
		}
	}
	return ids, nil
}

// visitExploreCoverageBatches delivers sorted coverage IDs as bounded batches,
// stopping before the next batch on cancellation or a visit error. Each batch
// is capped to its own length so a caller appending to it cannot overwrite
// later IDs.
func visitExploreCoverageBatches(ctx context.Context, ids []int64, batchSize int, visit func([]int64) error) error {
	if visit == nil {
		return nil
	}
	for start := 0; start < len(ids); start += batchSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := min(start+batchSize, len(ids))
		if err := visit(ids[start:end:end]); err != nil {
			return err
		}
	}
	return nil
}

func buildExploreCandidateRank(search query.SearchSpec) (string, []any) {
	if search.Mode != query.SearchSemantic && search.Mode != query.SearchHybrid {
		return "NULL::BIGINT", nil
	}
	if len(search.CandidateMessageIDs) == 0 {
		return "NULL::BIGINT", nil
	}
	return "(list_position(?::BIGINT[], message_id) - 1)", []any{search.CandidateMessageIDs}
}

func validateResolvedSearch(search query.SearchSpec) (query.SearchProvenance, error) {
	if search.Mode == query.SearchNone {
		if search.Query != "" || search.CandidateMessageIDs != nil ||
			search.LexicalIndexRevision != "" || search.VectorGeneration != nil {
			return query.SearchProvenance{}, fmt.Errorf("%w: no-search mode contains search state", query.ErrInvalidExploreRequest)
		}
		return query.SearchProvenance{}, nil
	}
	if search.CandidateMessageIDs == nil {
		return query.SearchProvenance{}, fmt.Errorf("%w: %s search candidates are unresolved", query.ErrInvalidExploreRequest, search.Mode)
	}
	switch search.Mode {
	case query.SearchFullText:
		if search.LexicalIndexRevision == "" {
			return query.SearchProvenance{}, fmt.Errorf("%w: full-text lexical index revision is unresolved", query.ErrInvalidExploreRequest)
		}
		if search.VectorGeneration != nil {
			return query.SearchProvenance{}, fmt.Errorf("%w: full-text search contains vector provenance", query.ErrInvalidExploreRequest)
		}
		return query.SearchProvenance{LexicalIndexRevision: search.LexicalIndexRevision}, nil
	case query.SearchSemantic:
		if search.VectorGeneration == nil {
			return query.SearchProvenance{}, fmt.Errorf("%w: semantic vector generation is unresolved", query.ErrInvalidExploreRequest)
		}
		if search.LexicalIndexRevision != "" {
			return query.SearchProvenance{}, fmt.Errorf("%w: semantic search contains lexical provenance", query.ErrInvalidExploreRequest)
		}
		return query.SearchProvenance{VectorGeneration: search.VectorGeneration}, nil
	case query.SearchHybrid:
		if search.LexicalIndexRevision == "" {
			return query.SearchProvenance{}, fmt.Errorf("%w: hybrid lexical index revision is unresolved", query.ErrInvalidExploreRequest)
		}
		if search.VectorGeneration == nil {
			return query.SearchProvenance{}, fmt.Errorf("%w: hybrid vector generation is unresolved", query.ErrInvalidExploreRequest)
		}
		return query.SearchProvenance{
			LexicalIndexRevision: search.LexicalIndexRevision,
			VectorGeneration:     search.VectorGeneration,
		}, nil
	default:
		return query.SearchProvenance{}, fmt.Errorf("%w: unknown search mode %q", query.ErrInvalidExploreRequest, search.Mode)
	}
}

type exploreConditionDialect struct {
	unicodeLower   func(string) string
	envelopeColumn string
	dateComparison func(string, string) string
	dateParam      func(time.Time) any
	messageTypes   func(string, []string) (string, []any)
	candidates     func([]int64) (string, []any)
	domainMembers  func(string) (string, []any)
}

func buildExploreConditions(request query.ExploreRequest) (string, []any) {
	return buildExploreConditionsWithDialect(request, duckDBExploreDialect())
}

func duckDBExploreDialect() exploreConditionDialect {
	return exploreConditionDialect{
		unicodeLower:   func(column string) string { return "LOWER(" + column + ")" },
		envelopeColumn: "envelope_address",
		dateComparison: func(column, operator string) string { return column + " " + operator + " CAST(? AS TIMESTAMP)" },
		dateParam:      func(value time.Time) any { return value.UTC() },
		messageTypes:   query.DuckDBMessageTypeCondition,
		candidates: func(ids []int64) (string, []any) {
			// Large literal lists cost more to parse than the bound array.
			if len(ids) > 4096 {
				return "message_id IN (SELECT UNNEST(?::BIGINT[]))", []any{ids}
			}
			return "message_id IN (" + search.IDList(ids) + ")", nil
		},
	}
}

func (e *Engine) domainMessagesSQL(query identityindex.DomainQuery, value string) string {
	members := `read_parquet('` + parquetviews.QuotePath(e.ParquetPath(identityindex.DatasetDomainMembers)) + `', hive_partitioning=false)`
	return identityindex.DomainMessagesSQL(query, members, "messages", value)
}

func (e *Engine) exploreConditions(request query.ExploreRequest) (string, []any) {
	dialect := duckDBExploreDialect()
	dialect.domainMembers = func(value string) (string, []any) {
		return `message_id IN (` + e.domainMessagesSQL(identityindex.DomainFilter, "lower(?)") + `)`, []any{value, value}
	}
	return buildExploreConditionsWithDialect(request, dialect)
}

func buildExploreConditionsWithDialect(request query.ExploreRequest, dialect exploreConditionDialect) (string, []any) {
	var conditions []string
	var args []any
	if request.SentOnly {
		conditions = append(conditions, sentIdentityConditions("true"))
	}
	if request.PersonInteractionsOnly {
		conditions = append(conditions, `(`+identityindex.EntryKindSQL("analytical_entries.message_type")+` NOT IN ('event', 'meeting') OR analytical_entries.message_id IN (
			SELECT message_id FROM relationship_owner_event_messages
		))`)
	}
	appendIntAnyOf := func(values []int64, expression string) {
		if len(values) == 0 {
			return
		}
		parts := make([]string, len(values))
		for i, value := range values {
			parts[i] = expression
			args = append(args, value)
		}
		conditions = append(conditions, "("+strings.Join(parts, " OR ")+")")
	}
	appendIntAnyOf(request.Context.SourceIDs, "source_id = ?")
	if scope := request.Context.ConversationScope.Condition(""); scope != "" {
		conditions = append(conditions, scope)
	}
	mailboxConditions, mailboxArgs := query.MailboxStateConditions(request.Context, "")
	conditions = append(conditions, mailboxConditions...)
	args = append(args, mailboxArgs...)

	if scopeConditions, scopeArgs := search.AccountScopeConditions(request.Context.AccountScopes, "account_m"); len(scopeConditions) > 0 {
		conditions = append(conditions, "message_id IN (SELECT account_m.id FROM messages account_m WHERE "+strings.Join(scopeConditions, " AND ")+")")
		args = append(args, scopeArgs...)
	}
	if identityCondition, identityArgs := buildIdentityPredicateCondition(request.Context.Identity, "", dialect.unicodeLower, dialect.envelopeColumn); identityCondition != "" {
		conditions = append(conditions, identityCondition)
		args = append(args, identityArgs...)
	}
	appendParticipantGroup := func(values []int64) {
		if len(values) == 0 {
			return
		}
		parts := make([]string, len(values))
		for i, value := range values {
			// Test the same sender, recipient, and roster membership as the
			// list columns without aggregating lists for the whole archive.
			parts[i] = `(sender_id = ? OR message_id IN (
				SELECT participant_recipient.message_id FROM message_recipients participant_recipient
				WHERE participant_recipient.participant_id = ?
			) OR conversation_id IN (
				SELECT participant_member.conversation_id FROM conversation_participants participant_member
				WHERE participant_member.participant_id = ?
			))`
			args = append(args, value, value, value)
		}
		conditions = append(conditions, "("+strings.Join(parts, " OR ")+")")
	}
	appendParticipantGroup(request.Context.ParticipantIDs)
	appendDomainGroup := func(values []string) {
		if len(values) == 0 {
			return
		}
		parts := make([]string, len(values))
		for i, value := range values {
			if dialect.domainMembers != nil && value != "" {
				var memberArgs []any
				parts[i], memberArgs = dialect.domainMembers(value)
				args = append(args, memberArgs...)
				continue
			}
			// Test the same sender, recipient, and roster membership as the
			// list columns without aggregating lists for the whole archive.
			parts[i] = `(` + dialect.unicodeLower("sender_domain") + ` = ` + dialect.unicodeLower("?") + ` OR message_id IN (
				SELECT domain_recipient.message_id FROM message_recipients domain_recipient
				JOIN participants domain_person ON domain_person.id = domain_recipient.participant_id
				WHERE COALESCE(` + identityindex.SenderDomainExpr("domain_recipient", "domain_person") + `, '') = ` + dialect.unicodeLower("?") + `
			) OR conversation_id IN (
				SELECT domain_member.conversation_id FROM conversation_participants domain_member
				JOIN participants domain_person ON domain_person.id = domain_member.participant_id
				WHERE COALESCE(domain_person.domain, '') = ` + dialect.unicodeLower("?") + `
			))`
			args = append(args, value, value, value)
		}
		conditions = append(conditions, "("+strings.Join(parts, " OR ")+")")
	}
	appendDomainGroup(request.Context.Domains)
	appendMailingListGroup := func(values []string) {
		if len(values) == 0 {
			return
		}
		parts := make([]string, len(values))
		for i, value := range values {
			parts[i] = "(list_id IS NOT NULL AND " + dialect.unicodeLower("COALESCE(list_id, '')") + " = " + dialect.unicodeLower("?") + ")"
			args = append(args, value)
		}
		conditions = append(conditions, "("+strings.Join(parts, " OR ")+")")
	}
	appendMailingListGroup(request.Context.MailingLists)
	// AdditionalParticipantGroups/AdditionalDomainGroups implement a
	// drill-down conjunction (A∩B): each group is its own parenthesized OR
	// using the same predicate shape as the primary group above, and every
	// group is AND'd into the overall condition list alongside it.
	for _, group := range request.Context.AdditionalParticipantGroups {
		appendParticipantGroup(group)
	}
	for _, group := range request.Context.AdditionalDomainGroups {
		appendDomainGroup(group)
	}
	for _, group := range request.Context.AdditionalMailingListGroups {
		appendMailingListGroup(group)
	}
	// duckDBMessageTypeCondition treats "email" as also matching NULL/empty
	// message_type: legacy rows imported before message_type existed are email.
	if messageTypeCondition, messageTypeArgs := dialect.messageTypes("", request.Context.MessageTypes); messageTypeCondition != "" {
		conditions = append(conditions, messageTypeCondition)
		args = append(args, messageTypeArgs...)
	}
	if len(request.Context.Kinds) > 0 {
		placeholders := make([]string, len(request.Context.Kinds))
		for i, kind := range request.Context.Kinds {
			placeholders[i] = "?"
			args = append(args, string(kind))
		}
		kind := "CASE WHEN " + identityindex.IsChatSQL("message_type", "conversation_type") +
			" THEN 'conversation' ELSE " + identityindex.EntryKindSQL("message_type") + " END"
		conditions = append(conditions, "("+kind+") IN ("+strings.Join(placeholders, ",")+")")
	}
	// CAST(? AS TIMESTAMP) pins the bound time to its UTC wall clock. The Go
	// DuckDB driver binds time.Time as TIMESTAMP WITH TIME ZONE; left uncast,
	// the comparison would coerce the naive-UTC occurred_at column to
	// TIMESTAMPTZ on every row — a per-row ICU session-timezone conversion
	// (the relationship index avoids the same measured conversion hazard).
	occurredAt := request.Context.ViewerTime("message_id", "occurred_at")
	if request.Context.After != nil {
		conditions = append(conditions, dialect.dateComparison(occurredAt, ">="))
		args = append(args, dialect.dateParam(*request.Context.After))
	}
	if request.Context.Before != nil {
		conditions = append(conditions, dialect.dateComparison(occurredAt, "<"))
		args = append(args, dialect.dateParam(*request.Context.Before))
	}
	switch request.Context.Deletion {
	case query.DeletionAny:
	case query.DeletionActive:
		conditions = append(conditions, "NOT deleted_from_source")
	case query.DeletionDeleted:
		conditions = append(conditions, "deleted_from_source")
	}
	if request.Search.CandidateMessageIDs != nil {
		if len(request.Search.CandidateMessageIDs) == 0 {
			conditions = append(conditions, "false")
		} else {
			condition, candidateArgs := dialect.candidates(request.Search.CandidateMessageIDs)
			conditions = append(conditions, condition)
			args = append(args, candidateArgs...)
		}
	}
	if len(conditions) == 0 {
		return "true", args
	}
	return strings.Join(conditions, " AND "), args
}

func buildIdentityPredicateCondition(identity *query.IdentityPredicate, prefix string, lower func(string) string, envelopeColumn string) (string, []any) {
	if identity == nil {
		return "", nil
	}
	if identity.MatchNone {
		return "false", nil
	}
	outerPrefix := prefix
	if outerPrefix == "" {
		// Correlated subqueries below also read message_recipients.message_id.
		// Qualify the outer reference so SQL name resolution cannot bind both
		// sides of the correlation to the inner table and turn it into a
		// tautology.
		outerPrefix = "analytical_entries."
	}
	args := []any{identity.SourceID}
	participantMatch := func(column string) string {
		// An email identity may legitimately resolve zero participants (a
		// merge absorbed the alias's participant row and dropped the
		// address); the envelope comparison still applies, so this branch
		// renders as unmatchable instead of invalid SQL.
		if len(identity.ParticipantIDs) == 0 {
			return "false"
		}
		parts := make([]string, len(identity.ParticipantIDs))
		for i, participantID := range identity.ParticipantIDs {
			parts[i] = column + " = ?"
			args = append(args, participantID)
		}
		return "(" + strings.Join(parts, " OR ") + ")"
	}
	// recipientRowMatch renders the identity comparison for one
	// message_recipients row. For an email-shaped identity the envelope
	// snapshot (message_recipients.envelope_address, the header address
	// written at email ingest) is authoritative: it is immutable under
	// participant merges, so comparing it keeps one alias's filter from
	// selecting mail sent through another alias that the merge survivor now
	// also carries. The sibling email_address column must not be used here:
	// it is the resolved address, falling back to the participant's current
	// address, so it moves under merges and would defeat alias-precise
	// matching.
	// Rows without a snapshot (legacy ingests, non-email writers) fall
	// back to the resolved participant IDs, and non-email identifier
	// types (phone, matrix, handles) have no envelope column at all, so
	// they keep the participant rules that mirror baked is_from_me
	// attribution (see ResolveAccountIdentityContext). Email comparison
	// stays case-insensitive, matching attribution's email rule.
	//
	// fallbackGuard scopes the email-identifier fallback beyond the row. For
	// the sender it must mirror attribution's message-level rule: ANY
	// non-empty From envelope on the message suppresses participant
	// matching, so a mixed message (one populated snapshot, one legacy NULL
	// row) is not selected through the NULL row when attribution stored it
	// as not-from-me. The identifier-less participant mode is deliberately
	// broader than attribution parity and takes no guard.
	recipientRowMatch := func(alias, fallbackGuard string) string {
		if identity.EmailIdentifier == "" {
			return participantMatch(alias + ".participant_id")
		}
		args = append(args, identity.EmailIdentifier)
		column := alias + "." + envelopeColumn
		envelope := "(COALESCE(" + column + ", '') <> '' AND " + lower("COALESCE("+column+", '')") + " = " + lower("?") + ")"
		if len(identity.ParticipantIDs) == 0 {
			return envelope
		}
		return "(" + envelope + " OR (COALESCE(" + alias + "." + envelopeColumn + ", '') = '' AND " +
			participantMatch(alias+".participant_id") + fallbackGuard + "))"
	}
	senderCondition := func() string {
		senderFallbackGuard := ` AND NOT EXISTS (
			SELECT 1 FROM message_recipients identity_mr_sender_envelope
			WHERE identity_mr_sender_envelope.message_id = ` + outerPrefix + `message_id
			  AND identity_mr_sender_envelope.recipient_type = 'from'
			  AND COALESCE(identity_mr_sender_envelope.` + envelopeColumn + `, '') <> ''
		)`
		explicitFrom := `EXISTS (
			SELECT 1 FROM message_recipients identity_mr_sender
			WHERE identity_mr_sender.message_id = ` + outerPrefix + `message_id
			  AND identity_mr_sender.recipient_type = 'from'
			  AND ` + recipientRowMatch("identity_mr_sender", senderFallbackGuard) + `
		)`
		directFallback := `(
			NOT EXISTS (
				SELECT 1 FROM message_recipients identity_mr_from
				WHERE identity_mr_from.message_id = ` + outerPrefix + `message_id
				  AND identity_mr_from.recipient_type = 'from'
			)
			AND ` + participantMatch(outerPrefix+"sender_id") + `
		)`
		return "(" + explicitFrom + " OR " + directFallback + ")"
	}
	recipientCondition := func() string {
		return `EXISTS (
			SELECT 1 FROM message_recipients identity_mr_recipient
			WHERE identity_mr_recipient.message_id = ` + outerPrefix + `message_id
			  AND identity_mr_recipient.recipient_type IN ('to', 'cc', 'bcc')
			  AND ` + recipientRowMatch("identity_mr_recipient", "") + `
		)`
	}
	var directionCondition string
	switch identity.Direction {
	case query.IdentityDirectionAny:
		directionCondition = "(" + senderCondition() + " OR " + recipientCondition() + ")"
	case query.IdentityDirectionSender:
		directionCondition = senderCondition()
	case query.IdentityDirectionRecipient:
		directionCondition = recipientCondition()
	}
	return "(" + outerPrefix + "source_id = ? AND " + directionCondition + ")", args
}

// buildExploreSQL builds the entry-row page query. counterpart_participant_id
// reuses the exact person-level owner-cluster resolution used by relationship
// analytics: owners are unioned across sources (an address confirmed
// as "me" on any account is never "the other side" of an entry, even in a
// different source's archive) and expanded through participant_clusters so
// an owner's clustered alias is still recognized as the owner. An outbound
// entry also treats its message-relative owner cluster as the owner, covering
// aliases that the global primary-email guard intentionally excludes. The
// smallest remaining participant ID on the entry is returned. If neither a
// global owner nor a message-relative outbound owner is known, the column is
// NULL — never a guess at "the other side" from participant_ids[0] alone.
func buildExploreSQL(conditions, candidateRankExpression, clustersGlob, ownersGlob, order string) string {
	return buildExploreLogicalSQLWithCandidateRank(conditions, candidateRankExpression) + fmt.Sprintf(`
), counted AS (
    SELECT *, COUNT(*) OVER () AS total_count
    FROM logical_entries
), page AS MATERIALIZED (
    SELECT * FROM counted
    ORDER BY `+order+`
    LIMIT ? OFFSET ?
), page_senders AS (
    %s
), clusters AS (
    SELECT participant_id, canonical_id FROM read_parquet('%s', hive_partitioning=false)
), owners AS (
    SELECT DISTINCT participant_id FROM read_parquet('%s', hive_partitioning=false)
), canon AS (
    %s
), owner_canon AS (
    SELECT DISTINCT cn.canonical_id FROM owners o JOIN canon cn ON cn.participant_id = o.participant_id
), owner_participant_ids AS (
    SELECT DISTINCT cn.participant_id FROM canon cn
    WHERE cn.canonical_id IN (SELECT canonical_id FROM owner_canon)
), message_owner_canon AS (
    SELECT m.conversation_id AS owner_conversation_id, NULL AS message_id, cn.canonical_id
    FROM messages m
    JOIN canon cn ON cn.participant_id = m.owner_participant_id
    WHERE m.is_from_me AND m.conversation_id IS NOT NULL
    UNION ALL
    SELECT NULL AS owner_conversation_id, m.id AS message_id, cn.canonical_id
    FROM messages m
    JOIN canon cn ON cn.participant_id = m.owner_participant_id
    WHERE m.is_from_me
)
SELECT
    entry_key,
    entry_kind,
    anchor_message_id,
    conversation_id,
    occurred_at,
    source_id,
    source_type,
    source_identifier,
    message_type,
    conversation_type,
    title,
    preview,
    CAST(COALESCE(to_json(participant_ids), '[]') AS VARCHAR) AS participant_ids,
    CAST(COALESCE(to_json(participant_labels), '[]') AS VARCHAR) AS participant_labels,
	strongest_matched_message_id,
    message_count,
    has_attachments,
    attachment_count,
    attachment_size,
    COALESCE(mailbox.inbox_state, 'unknown') AS inbox_state,
    COALESCE(mailbox.read_state, 'unknown') AS read_state,
    deleted_from_source,
    total_count,
    CASE WHEN NOT EXISTS (SELECT 1 FROM owners)
                  AND NOT EXISTS (SELECT 1 FROM message_owner_canon message_owner
                      WHERE (page.entry_kind = 'conversation' AND message_owner.owner_conversation_id = page.conversation_id)
                         OR (page.entry_kind <> 'conversation' AND message_owner.message_id = page.anchor_message_id)) THEN NULL
        ELSE (SELECT MIN(pid) FROM UNNEST(participant_ids) AS u(pid)
              WHERE pid IN (SELECT participant_id FROM canon)
                AND pid NOT IN (SELECT participant_id FROM owner_participant_ids)
                AND NOT EXISTS (
                    SELECT 1 FROM canon participant_canon
                    JOIN message_owner_canon message_owner ON message_owner.canonical_id = participant_canon.canonical_id
                    WHERE participant_canon.participant_id = pid
                      AND ((page.entry_kind = 'conversation' AND message_owner.owner_conversation_id = page.conversation_id)
                        OR (page.entry_kind <> 'conversation' AND message_owner.message_id = page.anchor_message_id))
                ))
    END AS counterpart_participant_id,
    COALESCE(senders.sender_label, '') AS sender_label, senders.sender_participant_id
FROM page
LEFT JOIN page_senders senders ON senders.sender_message_id = page.anchor_message_id
LEFT JOIN mailbox_state mailbox ON mailbox.message_id = page.anchor_message_id
`,
		parquetviews.SQLPageSenderLabels("SELECT anchor_message_id FROM page"), clustersGlob, ownersGlob, identityindex.CanonicalParticipantsSQL("participants", "clusters"))
}

func buildExploreCountSQL(conditions, candidateRankExpression string) string {
	return buildExploreLogicalSQLWithCandidateRank(conditions, candidateRankExpression) + `
)
SELECT COUNT(*) FROM logical_entries`
}

func buildExploreFastCountSQL(conditions, candidateRankExpression string) string {
	return buildExploreNarrowFilteredClassifiedCTE(conditions, candidateRankExpression) +
		exploreLogicalEntriesCTE(false) + `
)
SELECT COUNT(*) FROM logical_entries`
}

// buildExploreFastListingSQL builds the two-phase entry-row page query used
// unless the fast path is disabled for equivalence tests. Phase one selects the
// page (ORDER BY + LIMIT/OFFSET) from logical entries WITHOUT participant
// list columns, so the whole-archive per-message list aggregation inside
// analytical_entries is pruned; phase two rebuilds participant_ids and
// participant_labels for the ≤limit page rows only, from the same base tables
// with the same expressions the view uses:
//
//   - a non-conversation entry is one message (its anchor), whose analytical
//     participant list is its recipients plus its sender
//     (message_participant_links in sqlAnalyticalEntries);
//   - a conversation entry aggregates the message-level lists of the chat
//     messages that pass the same filter conditions ("membership"), plus the
//     conversation's own participant rows. Per-message
//     conversation-level lists are constant across a group, so the flattened
//     concat in the legacy chat arm reduces to this union.
//
// The total count runs as its own aggregate over the filtered population:
// COUNT(*) OVER () on the page pipeline would materialize every pre-LIMIT
// row, and a scalar subquery on logical_entries would force DuckDB to
// materialize the doubly-referenced CTE with its string columns (both
// measured slower). Bind order: condition args (filtered), candidate-rank
// args (classified), limit, offset (page), condition args again (membership),
// condition args again (total). Domain-filtered listings instead share the
// filtered population across all three consumers: repeated recipient and roster
// membership joins can exhaust the same memory budget. Their condition args
// are bound once. Listings without domain filters keep scalar rescans to avoid
// materializing the archive's message strings.
//
// Materialize the bounded page so its enrichment queries share those rows
// instead of inlining the full listing pipeline into each consumer. The page
// is chosen from logical_entry_keys, which carries no display strings; the
// page rows then read title, preview, and labels from their anchor messages.
//
// A conversation entry's links cover every member message, so they are joined
// to one recipient-and-sender stream and reduced to distinct participants
// before the list aggregation. Aggregating labels per link held every member
// message's labels in memory at once.
//
// Output columns, ordering, and pagination are identical to buildExploreSQL;
// TestExploreListingFastPathMatchesLegacy pins the equivalence.
func buildExploreFastListingSQL(conditions, candidateRankExpression, clustersGlob, ownersGlob string, shareFilteredPopulation bool, pageOrder string) string {
	population := "entry_core AS analytical_entries"
	populationConditions := conditions
	if shareFilteredPopulation {
		population = "filtered"
		populationConditions = "TRUE"
	}
	return buildExploreNarrowFilteredClassifiedCTE(conditions, candidateRankExpression) +
		exploreLogicalEntryKeysCTE() + fmt.Sprintf(`
), page_keys AS MATERIALIZED (
    SELECT * FROM logical_entry_keys
    ORDER BY `+pageOrder+`
    LIMIT ? OFFSET ?
), page AS MATERIALIZED (
    SELECT k.*,
        COALESCE(s.source_type, '') AS source_type,
        COALESCE(s.account_email, '') AS source_identifier,
        COALESCE(m.message_type, '') AS message_type,
        COALESCE(c.conversation_type, '') AS conversation_type,
        CASE WHEN k.entry_kind = 'conversation'
            THEN COALESCE(NULLIF(c.title, ''), 'Conversation')
            ELSE COALESCE(NULLIF(m.subject, ''), NULLIF(c.title, ''), m.snippet, '')
        END AS title,
        COALESCE(m.snippet, '') AS preview,
        m.is_from_me
    FROM page_keys k
    JOIN messages m ON m.id = k.anchor_message_id
    JOIN sources s ON s.id = m.source_id
    LEFT JOIN conversations c ON c.id = m.conversation_id
), membership AS (
    SELECT source_id, conversation_id, message_id
    FROM %s
    WHERE (%s) AND (%s)
), page_senders AS (
    %s
), page_messages AS (
    SELECT p.entry_key, p.anchor_message_id AS message_id
    FROM page p WHERE p.entry_kind <> 'conversation'
    UNION ALL
    SELECT p.entry_key, m.message_id
    FROM page p JOIN membership m
      ON m.source_id = p.source_id AND m.conversation_id = p.conversation_id
    WHERE p.entry_kind = 'conversation'
), page_participant_links AS (
    SELECT pm.entry_key, links.participant_id
    FROM page_messages pm JOIN (
        SELECT message_id, participant_id FROM message_recipients
        UNION ALL
        SELECT id AS message_id, sender_id AS participant_id
        FROM messages WHERE sender_id IS NOT NULL
    ) links ON links.message_id = pm.message_id
    UNION ALL
    SELECT p.entry_key, cp.participant_id
    FROM page p JOIN conversation_participants cp ON cp.conversation_id = p.conversation_id
    WHERE p.entry_kind = 'conversation'
), page_participants AS (
    SELECT entry_key, participant_id
    FROM page_participant_links
    GROUP BY entry_key, participant_id
), page_participant_facts AS (
    SELECT links.entry_key,
        list_sort(list_distinct(list(links.participant_id))) AS participant_ids,
        list_sort(list_distinct(list(%s))) AS participant_labels
    FROM page_participants links
    JOIN participants pt ON pt.id = links.participant_id
    GROUP BY links.entry_key
), total AS (
    SELECT COUNT(*) FILTER (WHERE NOT is_chat)
         + COUNT(DISTINCT (source_id, conversation_id)) FILTER (WHERE is_chat) AS total_count
    FROM (
        SELECT source_id, conversation_id,
            %s AS is_chat
        FROM %s
        WHERE %s
    )
), clusters AS (
    SELECT participant_id, canonical_id FROM read_parquet('%s', hive_partitioning=false)
), owners AS (
    SELECT DISTINCT participant_id FROM read_parquet('%s', hive_partitioning=false)
), canon AS (
    %s
), owner_canon AS (
    SELECT DISTINCT cn.canonical_id FROM owners o JOIN canon cn ON cn.participant_id = o.participant_id
), owner_participant_ids AS (
    SELECT DISTINCT cn.participant_id FROM canon cn
    WHERE cn.canonical_id IN (SELECT canonical_id FROM owner_canon)
), message_owner_canon AS (
    SELECT m.conversation_id AS owner_conversation_id, NULL AS message_id, cn.canonical_id
    FROM messages m
    JOIN canon cn ON cn.participant_id = m.owner_participant_id
    WHERE m.is_from_me AND m.conversation_id IN (SELECT conversation_id FROM page WHERE entry_kind = 'conversation')
    UNION ALL
    SELECT NULL AS owner_conversation_id, m.id AS message_id, cn.canonical_id
    FROM messages m
    JOIN canon cn ON cn.participant_id = m.owner_participant_id
    WHERE m.is_from_me AND m.id IN (SELECT anchor_message_id FROM page WHERE entry_kind <> 'conversation')
)
SELECT
    p.entry_key,
    p.entry_kind,
    p.anchor_message_id,
    p.conversation_id,
    p.occurred_at,
    p.source_id,
    p.source_type,
    p.source_identifier,
    p.message_type,
    p.conversation_type,
    p.title,
    p.preview,
    CAST(COALESCE(to_json(f.participant_ids), '[]') AS VARCHAR) AS participant_ids,
    CAST(COALESCE(to_json(f.participant_labels), '[]') AS VARCHAR) AS participant_labels,
	p.strongest_matched_message_id,
    p.message_count,
    p.has_attachments,
    p.attachment_count,
    p.attachment_size,
    COALESCE(mailbox.inbox_state, 'unknown') AS inbox_state,
    COALESCE(mailbox.read_state, 'unknown') AS read_state,
    p.deleted_from_source,
    (SELECT total_count FROM total) AS total_count,
    CASE WHEN NOT EXISTS (SELECT 1 FROM owners)
                  AND NOT EXISTS (SELECT 1 FROM message_owner_canon message_owner
                      WHERE (p.entry_kind = 'conversation' AND message_owner.owner_conversation_id = p.conversation_id)
                         OR (p.entry_kind <> 'conversation' AND message_owner.message_id = p.anchor_message_id)) THEN NULL
        ELSE (SELECT MIN(pid) FROM UNNEST(COALESCE(f.participant_ids, []::BIGINT[])) AS u(pid)
              WHERE pid IN (SELECT participant_id FROM canon)
                AND pid NOT IN (SELECT participant_id FROM owner_participant_ids)
                AND NOT EXISTS (
                    SELECT 1 FROM canon participant_canon
                    JOIN message_owner_canon message_owner ON message_owner.canonical_id = participant_canon.canonical_id
                    WHERE participant_canon.participant_id = pid
                      AND ((p.entry_kind = 'conversation' AND message_owner.owner_conversation_id = p.conversation_id)
                        OR (p.entry_kind <> 'conversation' AND message_owner.message_id = p.anchor_message_id))
                ))
    END AS counterpart_participant_id,
    COALESCE(senders.sender_label, '') AS sender_label, senders.sender_participant_id
FROM page p
LEFT JOIN page_senders senders ON senders.sender_message_id = p.anchor_message_id
LEFT JOIN mailbox_state mailbox ON mailbox.message_id = p.anchor_message_id
LEFT JOIN page_participant_facts f ON f.entry_key = p.entry_key
`,
		population, populationConditions, identityindex.IsChatSQL("message_type", "conversation_type"),
		parquetviews.SQLPageSenderLabels("SELECT anchor_message_id FROM page"),
		parquetviews.SQLAnalyticalEntriesParticipantLabel("pt"),
		identityindex.IsChatSQL("message_type", "conversation_type"), population, populationConditions,
		clustersGlob, ownersGlob, identityindex.CanonicalParticipantsSQL("participants", "clusters"))
}

// withCounterpartLabel appends counterpart_label to an entry page query:
// the counterpart's name, with the label participant_labels uses.
// participant_labels and participant_ids are sorted independently, so a
// client cannot pair them to name the other side of an entry itself.
// The outer ORDER BY preserves page order after the join.
func withCounterpartLabel(pageSQL, order string) string {
	return "SELECT page_rows.*, CASE WHEN page_rows.entry_kind <> 'conversation' OR cp.id IS NULL THEN '' ELSE " + parquetviews.SQLAnalyticalEntriesParticipantLabel("cp") + ` END AS counterpart_label
FROM (
` + pageSQL + `
) page_rows
LEFT JOIN participants cp ON cp.id = page_rows.counterpart_participant_id
ORDER BY ` + order
}

func buildExploreLogicalSQL(conditions string) string {
	return buildExploreLogicalSQLWithCandidateRank(conditions, "NULL::BIGINT")
}

// buildExploreLogicalSQLNoLists renders logical_entries without the
// participant list columns and avoids building archive-wide participant lists.
func buildExploreLogicalSQLNoLists(conditions string) string {
	return buildExploreNarrowFilteredClassifiedCTE(conditions, "NULL::BIGINT") +
		exploreLogicalEntriesCTE(false)
}

// buildExploreFilteredClassifiedCTE builds the "filtered" and "classified"
// CTEs shared by every query that projects analytical_entries into
// modality-neutral rows: buildExploreLogicalSQLWithCandidateRank's
// per-conversation-lifetime chat grouping, and
// buildRelationshipTimelineSQL's per-local-day chat burst grouping. The
// returned text ends with the "classified" CTE closed, ready for a caller to
// append ", <next_cte> AS (" and read from "classified".
func buildExploreFilteredClassifiedCTE(conditions, candidateRankExpression string) string {
	return `
WITH filtered AS (
    SELECT *
    FROM analytical_entries
    WHERE ` + conditions + `
), classified AS (
    SELECT *,
		` + candidateRankExpression + ` AS candidate_rank,
        ` + identityindex.IsChatSQL("message_type", "conversation_type") + ` AS is_chat,
        ` + identityindex.EntryKindSQL("message_type") + ` AS entry_kind
    FROM filtered
)`
}

// buildExploreNarrowFilteredClassifiedCTE is the scalar-only counterpart to
// buildExploreFilteredClassifiedCTE, used by listings and indexed grouping.
// It shadows the wide convenience-view name
// while evaluating conditions so identity predicates keep their established
// qualification without forcing participant-list aggregation.
func buildExploreNarrowFilteredClassifiedCTE(conditions, candidateRankExpression string) string {
	// The empty-domain fallback reads sender_domain.
	return "WITH " + parquetviews.BuildNarrowAnalyticalEntriesCTE("entry_core", strings.Contains(conditions, "sender_domain")) + `,
filtered AS (
	SELECT * FROM entry_core AS analytical_entries WHERE ` + conditions + `
), classified AS (
	SELECT *, ` + candidateRankExpression + ` AS candidate_rank,
		` + identityindex.IsChatSQL("message_type", "conversation_type") + ` AS is_chat,
		` + identityindex.EntryKindSQL("message_type") + ` AS entry_kind
	FROM filtered
)`
}

func buildExploreLogicalSQLWithCandidateRank(conditions, candidateRankExpression string) string {
	return buildExploreFilteredClassifiedCTE(conditions, candidateRankExpression) +
		exploreLogicalEntriesCTE(true)
}

const exploreEstimatedBytesSQL = identityindex.ExploreEstimatedBytesSQL

// exploreLogicalEntriesCTE renders the logical_entries CTE (appended directly
// after buildExploreFilteredClassifiedCTE, left unclosed for the caller).
// withParticipantLists controls whether the three participant list columns
// are projected. They come from per-message list aggregation over the whole
// archive inside analytical_entries, which dominates listing latency; the
// Explore fast path omits them here and rebuilds them for the ≤limit page
// rows only (see buildExploreFastListingSQL).
func exploreLogicalEntriesCTE(withParticipantLists bool) string {
	messageLists := ""
	conversationLists := ""
	if withParticipantLists {
		messageLists = `
        participant_ids,
        participant_labels,
		list_sort(list_distinct(list_concat(participant_domains, conversation_participant_domains))) AS participant_domains,`
		conversationLists = `
        list_sort(list_distinct(flatten(list(list_concat(participant_ids, conversation_participant_ids))))) AS participant_ids,
        list_sort(list_distinct(flatten(list(list_concat(participant_labels, conversation_participant_labels))))) AS participant_labels,
		list_sort(list_distinct(flatten(list(list_concat(participant_domains, conversation_participant_domains))))) AS participant_domains,`
	}
	return `, logical_entries AS (
    SELECT
        ` + query.SQLMessageEntryKeyExpr("") + ` AS entry_key,
        entry_kind,
        message_id AS anchor_message_id,
        conversation_id,
        occurred_at,
        source_id,
        source_type,
        source_identifier,
        message_type,
		list_id,
        conversation_type,
        COALESCE(NULLIF(subject, ''), NULLIF(conversation_title, ''), snippet, '') AS title,
        snippet AS preview,` + messageLists + `
		CASE WHEN candidate_rank IS NOT NULL THEN message_id ELSE NULL END AS strongest_matched_message_id,
		1::BIGINT AS message_count,
		(` + exploreEstimatedBytesSQL + `)::BIGINT AS estimated_bytes,
		(entry_kind = 'email' AND lower(source_type) IN ` + query.DeletableSourceTypesSQL + ` AND NOT internally_deleted AND NOT deleted_from_source AND NOT archive_only
			AND COALESCE(source_message_id, '') <> '') AS deletable,
		has_attachments,
		` + identityindex.MessageDirectionTimes + `,
        attachment_count::BIGINT AS attachment_count,
        attachment_size::BIGINT AS attachment_size,
        deleted_from_source
    FROM classified
    WHERE NOT is_chat

    UNION ALL

    SELECT
        ` + query.SQLConversationEntryKeyExpr("") + ` AS entry_key,
        'conversation' AS entry_kind,
        arg_max(message_id, struct_pack(occurred_at := occurred_at, message_id := message_id)) AS anchor_message_id,
        conversation_id,
        MAX(occurred_at) AS occurred_at,
        source_id,
        arg_max(source_type, struct_pack(occurred_at := occurred_at, message_id := message_id)) AS source_type,
        arg_max(source_identifier, struct_pack(occurred_at := occurred_at, message_id := message_id)) AS source_identifier,
        arg_max(message_type, struct_pack(occurred_at := occurred_at, message_id := message_id)) AS message_type,
		arg_max(list_id, struct_pack(occurred_at := occurred_at, message_id := message_id)) AS list_id,
        arg_max(conversation_type, struct_pack(occurred_at := occurred_at, message_id := message_id)) AS conversation_type,
        COALESCE(NULLIF(MAX(conversation_title), ''), 'Conversation') AS title,
        arg_max(snippet, struct_pack(occurred_at := occurred_at, message_id := message_id)) AS preview,` + conversationLists + `
		arg_min(message_id, struct_pack(candidate_rank := candidate_rank, message_id := message_id))
			FILTER (WHERE candidate_rank IS NOT NULL) AS strongest_matched_message_id,
		COUNT(*)::BIGINT AS message_count,
		SUM(` + exploreEstimatedBytesSQL + `)::BIGINT AS estimated_bytes,
		false AS deletable,
		bool_or(has_attachments) AS has_attachments,
		` + identityindex.ChatDirectionTimes + `,
        SUM(attachment_count)::BIGINT AS attachment_count,
        SUM(attachment_size)::BIGINT AS attachment_size,
        bool_or(deleted_from_source) AS deleted_from_source
    FROM classified
    WHERE is_chat
    GROUP BY source_id, conversation_id`
}

// exploreLogicalEntryKeysCTE renders logical_entry_keys: the logical entries
// of exploreLogicalEntriesCTE(false) reduced to the columns that select and
// order a page, plus the numeric summaries. The string columns a page displays
// (title, preview, source and type labels) are equal to the anchor message's
// values for both kinds of entry, so buildExploreFastListingSQL reads them for
// the page rows only. Carrying them through both full-archive arms concurrently
// multiplied listing memory by the query thread count.
func exploreLogicalEntryKeysCTE() string {
	return `, logical_entry_keys AS (
    SELECT
        ` + query.SQLMessageEntryKeyExpr("") + ` AS entry_key,
        entry_kind,
        message_id AS anchor_message_id,
        conversation_id,
        occurred_at,
        source_id,
        CASE WHEN candidate_rank IS NOT NULL THEN message_id ELSE NULL END AS strongest_matched_message_id,
        1::BIGINT AS message_count,
        has_attachments,
        attachment_count::BIGINT AS attachment_count,
        attachment_size::BIGINT AS attachment_size,
        deleted_from_source
    FROM classified
    WHERE NOT is_chat

    UNION ALL

    SELECT
        ` + query.SQLConversationEntryKeyExpr("") + ` AS entry_key,
        'conversation' AS entry_kind,
        arg_max(message_id, struct_pack(occurred_at := occurred_at, message_id := message_id)) AS anchor_message_id,
        conversation_id,
        MAX(occurred_at) AS occurred_at,
        source_id,
        arg_min(message_id, struct_pack(candidate_rank := candidate_rank, message_id := message_id))
            FILTER (WHERE candidate_rank IS NOT NULL) AS strongest_matched_message_id,
        COUNT(*)::BIGINT AS message_count,
        bool_or(has_attachments) AS has_attachments,
        SUM(attachment_count)::BIGINT AS attachment_count,
        SUM(attachment_size)::BIGINT AS attachment_size,
        bool_or(deleted_from_source) AS deleted_from_source
    FROM classified
    WHERE is_chat
    GROUP BY source_id, conversation_id`
}

// exploreEntryOrder renders the entry page order for a validated request:
// timeColumn in the requested direction (newest first by default), then the
// fixed source and entry-key tie-breakers that keep offset pages stable.
// columnPrefix qualifies the columns, such as "p.".
func exploreEntryOrder(request query.ExploreRequest, columnPrefix, timeColumn string) string {
	direction := sqlSortDirections[query.SortDirectionDesc]
	if len(request.Sort) == 1 {
		direction = sqlSortDirections[request.Sort[0].Direction]
	}
	return columnPrefix + timeColumn + " " + direction + ", " + columnPrefix + "source_id ASC, " + columnPrefix + "entry_key ASC"
}

func validateExploreRequest(request query.ExploreRequest) (query.SearchProvenance, error) {
	if err := search.ValidateAccountScopes(request.Context.AccountScopes); err != nil {
		return query.SearchProvenance{}, fmt.Errorf("%w: %w", query.ErrInvalidExploreRequest, err)
	}
	if request.Page.Offset < 0 || request.Page.Limit < 0 || request.Page.Limit > maxExploreEntryLimit {
		return query.SearchProvenance{}, fmt.Errorf("%w: page is outside the supported range", query.ErrInvalidExploreRequest)
	}
	if request.Context.Deletion != query.DeletionAny &&
		request.Context.Deletion != query.DeletionActive &&
		request.Context.Deletion != query.DeletionDeleted {
		return query.SearchProvenance{}, fmt.Errorf("%w: unknown deletion filter %q", query.ErrInvalidExploreRequest, request.Context.Deletion)
	}
	if len(request.Grouping) > 0 {
		return query.SearchProvenance{}, fmt.Errorf("%w: grouped exploration is not available in the entry-row query", query.ErrInvalidExploreRequest)
	}
	if request.Presentation != query.PresentationDefault && request.Presentation != query.PresentationTable {
		return query.SearchProvenance{}, fmt.Errorf("%w: unsupported presentation %q", query.ErrInvalidExploreRequest, request.Presentation)
	}
	if len(request.Sort) > 1 || (len(request.Sort) == 1 &&
		(request.Sort[0].Field != "sent_at" || sqlSortDirections[request.Sort[0].Direction] == "")) {
		return query.SearchProvenance{}, fmt.Errorf("%w: only sent_at sort, ascending or descending, is supported", query.ErrInvalidExploreRequest)
	}
	return validateResolvedSearch(request.Search)
}

func scanExploreRows(rows *sql.Rows, response *query.ExploreResponse) error {
	for rows.Next() {
		var row query.EntryRow
		var anchorID, conversationID, strongestMatchedMessageID, counterpartParticipantID sql.NullInt64
		var participantIDsJSON, participantLabelsJSON string
		if err := rows.Scan(
			&row.Key, &row.Kind, &anchorID, &conversationID, &row.OccurredAt,
			&row.SourceID, &row.SourceType, &row.SourceIdentifier,
			&row.MessageType, &row.ConversationType, &row.Title, &row.Preview,
			&participantIDsJSON, &participantLabelsJSON, &strongestMatchedMessageID, &row.MessageCount,
			&row.HasAttachments, &row.AttachmentCount, &row.AttachmentSize,
			&row.InboxState, &row.ReadState, &row.DeletedFromSource, &response.TotalCount, &counterpartParticipantID, &row.SenderLabel,
			&row.SenderParticipantID, &row.CounterpartLabel,
		); err != nil {
			return fmt.Errorf("scan analytical entry: %w", err)
		}
		if row.Title == row.Preview {
			row.Title = query.FlattenSnippet(row.Title)
		}
		row.Preview = query.FlattenSnippet(row.Preview)
		if anchorID.Valid {
			row.AnchorMessageID = &anchorID.Int64
		}
		if conversationID.Valid {
			row.ConversationID = &conversationID.Int64
		}
		if strongestMatchedMessageID.Valid {
			row.StrongestMatchedMessageID = &strongestMatchedMessageID.Int64
		}
		if counterpartParticipantID.Valid {
			row.CounterpartParticipantID = &counterpartParticipantID.Int64
		}
		if err := json.Unmarshal([]byte(participantIDsJSON), &row.ParticipantIDs); err != nil {
			return fmt.Errorf("decode analytical participant IDs: %w", err)
		}
		if err := json.Unmarshal([]byte(participantLabelsJSON), &row.ParticipantLabels, jsontext.AllowInvalidUTF8(true)); err != nil {
			return fmt.Errorf("decode analytical participant labels: %w", err)
		}
		row.MatchedSenderIdentities = make([]string, 0)
		row.MatchedRecipientIdentities = make([]string, 0)
		response.Rows = append(response.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate analytical entries: %w", err)
	}
	return nil
}

func (e *Engine) collectScopeCounts(ctx context.Context, request query.ExploreRequest, conditions string, args []any) error {
	if request.CollectScopeCounts == nil || len(request.Context.ConversationScope) == 0 {
		return nil
	}
	keys := buildExploreNarrowFilteredClassifiedCTE(conditions, "NULL::BIGINT") + exploreLogicalEntryKeysCTE() + ")"
	return request.ReadScopeCounts(ctx, e.DB().QueryContext, keys, "logical_entry_keys", args)
}
