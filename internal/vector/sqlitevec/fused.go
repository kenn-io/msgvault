//go:build sqlite_vec

package sqlitevec

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"go.kenn.io/kit/search/rrf"

	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/sqldialect"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
)

// Compile-time check that *Backend satisfies vector.FusingBackend.
var _ vector.FusingBackend = (*Backend)(nil)

// FusedSearch uses the bounded accelerator path when a ready Vec1 index is
// available, otherwise it retains the exact fused query.
func (b *Backend) FusedSearch(ctx context.Context, req vector.FusedRequest) ([]vector.FusedHit, vector.SearchMetadata, error) {
	release, err := b.acquirePolicyPublication(ctx, nil)
	if err != nil {
		return nil, vector.SearchMetadata{}, err
	}
	defer release()

	metadata := vector.SearchMetadata{}
	if len(req.QueryVec) > 0 {
		vectorHits, searchMeta, err := b.searchAccelerator(
			ctx, req.Generation, req.QueryVec, req.KPerSignal+1, req.Filter,
		)
		if err != nil {
			return nil, searchMeta, normalizeContextErr(ctx, err)
		}
		metadata = searchMeta
		if metadata.Accelerator == acceleratorKind || metadata.Accelerator == "exact-filter" {
			return b.fuseSignals(ctx, req, vectorHits, metadata)
		}
		if metadata.Accelerator == "" {
			metadata.Accelerator = "exact"
		}
		if req.Filter.IsEmpty() && req.KPerSignal > 0 {
			// Exact vector search already handles chunk collapse and deleted
			// messages using bounded hit lookups. Reuse it rather than build
			// the entire live-message population inside the fused SQL query.
			vectorHits, err = b.searchExact(ctx, req.Generation, req.QueryVec, req.KPerSignal+1, req.Filter)
			if err != nil {
				return nil, metadata, normalizeContextErr(ctx, err)
			}
			return b.fuseSignals(ctx, req, vectorHits, metadata)
		}
	}
	omission := candidateOmission{requestedLimit: req.Limit}
	hits, saturated, err := b.fusedSearchExact(ctx, req, &omission)
	metadata.PoolSaturated = saturated
	metadata.CandidatePoolOmitted = omission.omitted
	return hits, metadata, normalizeContextErr(ctx, err)
}

func (b *Backend) fuseSignals(
	ctx context.Context,
	req vector.FusedRequest,
	vectorHits []vector.Hit,
	metadata vector.SearchMetadata,
) ([]vector.FusedHit, vector.SearchMetadata, error) {
	poolLimit := max(req.KPerSignal, 0)
	vectorOverflow := len(vectorHits) > poolLimit
	vectorSaturated := metadata.PoolSaturated || vectorOverflow
	if vectorOverflow {
		vectorHits = vectorHits[:poolLimit]
	}

	omission := candidateOmission{vectorOverflow: vectorOverflow, requestedLimit: req.Limit}
	for _, hit := range vectorHits {
		omission.vectorIDs = append(omission.vectorIDs, hit.MessageID)
	}
	var bm25Hits []vector.FusedHit
	bm25Saturated := false
	if len(req.FTSTerms) > 0 {
		bm25Request := req
		bm25Request.QueryVec = nil
		bm25Request.Limit = poolLimit
		bm25Request.SubjectBoost = 1
		bm25Request.SubjectTerms = nil
		var err error
		bm25Hits, bm25Saturated, err = b.fusedSearchExact(ctx, bm25Request, &omission)
		if err != nil {
			return nil, vector.SearchMetadata{}, err
		}
	}

	byMessage := make(map[int64]vector.FusedHit, len(bm25Hits)+len(vectorHits))
	lexicalKeys := make([]int64, len(bm25Hits))
	semanticKeys := make([]int64, len(vectorHits))
	for i, hit := range bm25Hits {
		lexicalKeys[i] = hit.MessageID
		hit.VectorScore = math.NaN()
		byMessage[hit.MessageID] = hit
	}
	for i, vectorHit := range vectorHits {
		semanticKeys[i] = vectorHit.MessageID
		hit, exists := byMessage[vectorHit.MessageID]
		if !exists {
			hit = vector.FusedHit{MessageID: vectorHit.MessageID, BM25Score: math.NaN()}
		}
		hit.VectorScore = vectorHit.Score
		byMessage[vectorHit.MessageID] = hit
	}
	// Kit receives only identities. NaN means a missing signal in MsgVault's
	// result contract, and must not become a shared fusion score or key.
	fused, err := rrf.Fuse(float64(req.RRFK), []rrf.Leg[int64]{
		{Name: "lexical", Weight: 1, Keys: lexicalKeys},
		{Name: "semantic", Weight: 1, Keys: semanticKeys},
	})
	if err != nil {
		return nil, vector.SearchMetadata{}, fmt.Errorf("fuse search signals: %w", err)
	}
	hits := make([]vector.FusedHit, len(fused))
	for i, result := range fused {
		hit := byMessage[result.Key]
		hit.RRFScore = result.Score
		hits[i] = hit
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].RRFScore != hits[j].RRFScore {
			return hits[i].RRFScore > hits[j].RRFScore
		}
		return hits[i].MessageID < hits[j].MessageID
	})
	if req.SubjectBoost > 1 && len(req.SubjectTerms) > 0 {
		b.applySubjectBoost(ctx, hits, req.SubjectTerms, req.SubjectBoost)
	}
	if len(hits) > req.Limit {
		hits = hits[:req.Limit]
	}
	metadata.CandidatePoolOmitted = omission.omitted
	if len(req.FTSTerms) == 0 {
		metadata.CandidatePoolOmitted = vectorOverflow && req.Limit >= len(vectorHits)
	}
	metadata.PoolSaturated = bm25Saturated || vectorSaturated
	return hits, metadata, nil
}

type candidateOmission struct {
	vectorIDs      []int64
	vectorOverflow bool
	requestedLimit int
	omitted        bool
}

// fusedSearchExact runs the single-query hybrid CTE (spec §5.3) by opening a
// fresh connection to the main msgvault.db with vectors.db ATTACHed.
// Filters resolve at the Go layer.
//
// The returned saturated flag indicates that either per-signal pool
// hit the KPerSignal cap. Both branches are over-fetched by one row
// (BM25 via LIMIT KPerSignal+1, ANN via k=KPerSignal+1) and trimmed to
// KPerSignal before fusion. The extra "probe" row exists only so the
// outer query can report whether the pool was full on either side.
func (b *Backend) fusedSearchExact(ctx context.Context, req vector.FusedRequest, omission *candidateOmission) ([]vector.FusedHit, bool, error) {
	if err := vector.ValidateFilter(req.Filter); err != nil {
		return nil, false, err
	}
	if req.QueryVec == nil && len(req.FTSTerms) == 0 {
		return nil, false, errors.New("FusedSearch: neither vector nor FTS query provided")
	}

	var dim int
	err := b.db.QueryRowContext(ctx,
		`SELECT dimension FROM index_generations WHERE id = ?`, int64(req.Generation)).Scan(&dim)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, fmt.Errorf("%w: %d", vector.ErrUnknownGeneration, req.Generation)
	}
	if err != nil {
		return nil, false, fmt.Errorf("lookup generation %d: %w", req.Generation, err)
	}
	if req.QueryVec != nil && len(req.QueryVec) != dim {
		return nil, false, fmt.Errorf("%w: query has %d dims, gen has %d",
			vector.ErrDimensionMismatch, len(req.QueryVec), dim)
	}

	conn, err := b.openFusedConn(ctx)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = conn.Close() }()

	hasMessageType, err := sqliteColumnExists(ctx, conn, "messages", "message_type")
	if err != nil {
		return nil, false, err
	}
	hasListID := false
	if len(req.Filter.ListIDSubstrings) > 0 || len(req.Filter.ListIDExactGroups) > 0 || req.Filter.ListID != "" || len(req.Filter.Exclude.ListIDSubstrings) > 0 {
		hasListID, err = sqliteColumnExists(ctx, conn, "messages", "list_id")
		if err != nil {
			return nil, false, err
		}
		if !hasListID {
			return nil, false, errors.New(listIDSchemaRequiredErrorText)
		}
	}

	messageIDs, err := idsToJSON(req.Filter.MessageIDs)
	if err != nil {
		return nil, false, fmt.Errorf("encode message_ids: %w", err)
	}
	sourceIDs, err := idsToJSON(req.Filter.SourceIDs)
	if err != nil {
		return nil, false, fmt.Errorf("encode source_ids: %w", err)
	}
	var conversationIDs sql.NullString
	conversationSQL := ""
	if len(req.Filter.ConversationIDs) > 0 {
		conversationIDs, err = idsToJSON(req.Filter.ConversationIDs)
		if err != nil {
			return nil, false, fmt.Errorf("encode conversation_ids: %w", err)
		}
		conversationSQL = `AND m.conversation_id IN (SELECT value FROM json_each(:conversation_ids))`
	}
	if scope := req.Filter.ConversationScope.Condition("m."); scope != "" {
		conversationSQL += " AND " + scope
	}
	var exactMessageTypes []string
	includeLegacyEmail := false
	for _, value := range req.Filter.MessageTypes {
		if strings.EqualFold(value, "email") {
			includeLegacyEmail = true
		} else {
			exactMessageTypes = append(exactMessageTypes, value)
		}
	}
	messageTypes, err := stringsToJSON(exactMessageTypes)
	if err != nil {
		return nil, false, fmt.Errorf("encode message_types: %w", err)
	}
	senderGroupSQL, senderGroupArgs, err := senderGroupClauses(req.Filter.SenderGroups)
	if err != nil {
		return nil, false, fmt.Errorf("encode sender_groups: %w", err)
	}
	senderExactGroupSQL, senderExactGroupArgs, err := senderExactGroupClauses(req.Filter.SenderExactGroups)
	if err != nil {
		return nil, false, fmt.Errorf("encode sender_exact_groups: %w", err)
	}
	recipientAnyGroupSQL, recipientAnyGroupArgs, err := recipientAnyGroupClauses(req.Filter.RecipientAnyGroups)
	if err != nil {
		return nil, false, fmt.Errorf("encode recipient_any_groups: %w", err)
	}
	toGroupSQL, toGroupArgs, err := recipientGroupClauses("to", req.Filter.ToGroups)
	if err != nil {
		return nil, false, fmt.Errorf("encode to_groups: %w", err)
	}
	ccGroupSQL, ccGroupArgs, err := recipientGroupClauses("cc", req.Filter.CcGroups)
	if err != nil {
		return nil, false, fmt.Errorf("encode cc_groups: %w", err)
	}
	bccGroupSQL, bccGroupArgs, err := recipientGroupClauses("bcc", req.Filter.BccGroups)
	if err != nil {
		return nil, false, fmt.Errorf("encode bcc_groups: %w", err)
	}
	labelGroupSQL, labelGroupArgs, err := labelGroupClauses(req.Filter.LabelGroups)
	if err != nil {
		return nil, false, fmt.Errorf("encode label_groups: %w", err)
	}
	var hasAttachment sql.NullBool
	if req.Filter.HasAttachment != nil {
		hasAttachment = sql.NullBool{Valid: true, Bool: *req.Filter.HasAttachment}
	}
	var after, before sql.NullString
	if req.Filter.After != nil {
		after = sql.NullString{Valid: true, String: req.Filter.After.UTC().Format(time.RFC3339Nano)}
	}
	if req.Filter.Before != nil {
		before = sql.NullString{Valid: true, String: req.Filter.Before.UTC().Format(time.RFC3339Nano)}
	}
	var largerThan, smallerThan sql.NullInt64
	if req.Filter.LargerThan != nil {
		largerThan = sql.NullInt64{Valid: true, Int64: *req.Filter.LargerThan}
	}
	if req.Filter.SmallerThan != nil {
		smallerThan = sql.NullInt64{Valid: true, Int64: *req.Filter.SmallerThan}
	}
	// SubjectSubstrings all get AND-combined; encode as JSON so the CTE
	// can iterate via json_each and apply one LIKE per term without
	// blowing past the bound-parameter cap.
	var subjectPatterns sql.NullString
	if len(req.Filter.SubjectSubstrings) > 0 {
		patterns := make([]string, len(req.Filter.SubjectSubstrings))
		for i, term := range req.Filter.SubjectSubstrings {
			patterns[i] = "%" + strings.ToLower(escapeLikeSubject(term)) + "%"
		}
		buf, err := json.Marshal(patterns, json.Deterministic(true))
		if err != nil {
			return nil, false, fmt.Errorf("encode subject patterns: %w", err)
		}
		subjectPatterns = sql.NullString{Valid: true, String: string(buf)}
	}
	var listIDPatterns sql.NullString
	if len(req.Filter.ListIDSubstrings) > 0 {
		patterns := make([]string, len(req.Filter.ListIDSubstrings))
		for i, term := range req.Filter.ListIDSubstrings {
			patterns[i] = "%" + escapeLikeSubject(term) + "%"
		}
		buf, err := json.Marshal(patterns, json.Deterministic(true))
		if err != nil {
			return nil, false, fmt.Errorf("encode list id patterns: %w", err)
		}
		listIDPatterns = sql.NullString{Valid: true, String: string(buf)}
	}
	var exactListID sql.NullString
	if req.Filter.ListID != "" {
		exactListID = sql.NullString{Valid: true, String: req.Filter.ListID}
	}
	var exactListIDGroups sql.NullString
	if len(req.Filter.ListIDExactGroups) > 0 {
		buf, err := json.Marshal(req.Filter.ListIDExactGroups, json.Deterministic(true))
		if err != nil {
			return nil, false, fmt.Errorf("encode exact list id groups: %w", err)
		}
		exactListIDGroups = sql.NullString{Valid: true, String: string(buf)}
	}

	vecTable := "vec." + VectorTableName(dim)

	// The sqlite-vec virtual table requires `k = <int literal>` rather
	// than a bound parameter; we interpolate KPerSignal directly (it is
	// a trusted integer from the caller's request).
	//
	// For saturation detection we pull KPerSignal+1 rows from the BM25
	// CTE and then trim to the first K in bm25_used before fusion. The
	// unused K+1 row exists only so the outer query can report whether
	// the pool was full.
	kPlus1 := req.KPerSignal + 1
	// Two over-fetch dimensions stacked on the ANN side:
	//   - chunk-level: vec0 returns top-K chunks; with N chunks/msg
	//     the top-K could pack from a few messages' tail chunks. Multiply
	//     by chunkOverfetchFactor so the GROUP BY can still recover
	//     KPerSignal distinct messages. The widening loop below grows
	//     this further when the initial multiplier under-shoots.
	//   - K+1 probe: the trailing +1 (kPlus1) lets ann_used report
	//     saturation when the pool runs full, identical to the BM25 side.
	knnLimit := b.vec0KNNLimit()
	chunkK := min(kPlus1*chunkOverfetchFactor, knnLimit)

	// filterWhere is the WHERE clause shared by both the chunk-ceiling
	// pre-query and the `filtered` CTE inside the fused query: this
	// guarantees the ceiling's "is this message included" predicate
	// stays bit-for-bit aligned with the live one without forcing
	// callers (or the test suite) to keep two copies in sync.
	messageTypeSQL := `AND (:message_type_filter = 0 OR :include_legacy_email = 1)`
	if hasMessageType {
		messageTypeSQL = `AND (
			:message_type_filter = 0
			OR m.message_type IN (SELECT value FROM json_each(:message_types))
			OR (:include_legacy_email = 1 AND (m.message_type = 'email' OR m.message_type IS NULL OR m.message_type = ''))
		)`
	}
	listIDSQL := ""
	if hasListID {
		listIDSQL = fmt.Sprintf(`AND (:list_id IS NULL OR %s(COALESCE(m.list_id, '')) = %s(:list_id))
		AND (:list_id_patterns IS NULL OR NOT EXISTS (
			SELECT 1 FROM json_each(:list_id_patterns) lp
			 WHERE m.list_id IS NULL OR %s(m.list_id) NOT LIKE %s(lp.value) ESCAPE '\'))
		AND (:list_id_exact_groups IS NULL OR NOT EXISTS (
			SELECT 1 FROM json_each(:list_id_exact_groups) lg
			 WHERE NOT EXISTS (
				SELECT 1 FROM json_each(lg.value) lv
				 WHERE %s(COALESCE(m.list_id, '')) = %s(lv.value))))`,
			sqliteutil.UnicodeLowerFunction, sqliteutil.UnicodeLowerFunction,
			sqliteutil.UnicodeLowerFunction, sqliteutil.UnicodeLowerFunction,
			sqliteutil.UnicodeLowerFunction, sqliteutil.UnicodeLowerFunction)
	}

	filenameSQL := ""
	var filenamePatterns string
	if len(req.Filter.FilenameSubstrings) > 0 {
		patterns := make([]string, len(req.Filter.FilenameSubstrings))
		for i, term := range req.Filter.FilenameSubstrings {
			patterns[i] = "%" + escapeLikeSubject(term) + "%"
		}
		buf, err := json.Marshal(patterns, json.Deterministic(true))
		if err != nil {
			return nil, false, fmt.Errorf("encode filename filters: %w", err)
		}
		filenamePatterns = string(buf)
		filenameSQL = fmt.Sprintf(`AND NOT EXISTS (SELECT 1 FROM json_each(:filename_patterns) fp WHERE NOT EXISTS (SELECT 1 FROM attachments fa WHERE fa.message_id = m.id AND %s(fa.filename) LIKE %s(fp.value) ESCAPE '\'))`, sqliteutil.UnicodeLowerFunction, sqliteutil.UnicodeLowerFunction)
	}

	filterWhere := fmt.Sprintf(`%s
       AND (:message_ids IS NULL OR m.id IN (SELECT value FROM json_each(:message_ids)))
       AND (:source_ids IS NULL OR m.source_id IN (SELECT value FROM json_each(:source_ids)))
	   %s
       %s
       %s
       %s
       %s
       %s
	   %s
	   %s
       AND (:has_attachment IS NULL OR m.has_attachments = :has_attachment)
       AND (:after IS NULL OR julianday(m.sent_at) >= julianday(:after))
       AND (:before IS NULL OR julianday(m.sent_at) < julianday(:before))
       AND (:larger_than IS NULL OR m.size_estimate > :larger_than)
       AND (:smaller_than IS NULL OR m.size_estimate < :smaller_than)
       AND (:subject_patterns IS NULL OR NOT EXISTS (
             SELECT 1 FROM json_each(:subject_patterns) sp
              WHERE m.subject IS NULL OR %s(m.subject) NOT LIKE sp.value ESCAPE '\'))
	   %s
	   %s`,
		b.liveMessageWhere("m"), conversationSQL, messageTypeSQL, senderGroupSQL, senderExactGroupSQL,
		recipientAnyGroupSQL, toGroupSQL, ccGroupSQL, bccGroupSQL,
		sqliteutil.UnicodeLowerFunction, labelGroupSQL, listIDSQL+"\n"+filenameSQL)
	var senderArgs []any
	// Resolve sender terms before building the fused query, and bind at most one
	// ID set per direction. SQLite expands the filtered CTE at each reference,
	// so a subquery per term would exceed SQLite's nesting limit.
	addSenderIDs := func(name, operator string, ids map[int64]struct{}) error {
		// An empty set must stay "[]": no message can match it.
		buf, err := json.Marshal(slices.Sorted(maps.Keys(ids)))
		if err != nil {
			return fmt.Errorf("encode %s: %w", name, err)
		}
		senderArgs = append(senderArgs, sql.Named(name, string(buf)))
		filterWhere += fmt.Sprintf(" AND m.id %s (SELECT value FROM json_each(:%s))", operator, name)
		return nil
	}
	if terms := req.Filter.SenderTerms; len(terms) > 0 {
		included, err := b.senderTermMessageIDs(ctx, conn, terms[0])
		if err != nil {
			return nil, false, err
		}
		for _, term := range terms[1:] {
			if len(included) == 0 {
				break
			}
			ids, err := b.senderTermMessageIDs(ctx, conn, term)
			if err != nil {
				return nil, false, err
			}
			maps.DeleteFunc(included, func(id int64, _ struct{}) bool {
				_, ok := ids[id]
				return !ok
			})
		}
		if err := addSenderIDs("sender_ids", "IN", included); err != nil {
			return nil, false, err
		}
	}
	if terms := req.Filter.Exclude.SenderTerms; len(terms) > 0 {
		excluded := make(map[int64]struct{})
		for _, term := range terms {
			ids, err := b.senderTermMessageIDs(ctx, conn, term)
			if err != nil {
				return nil, false, err
			}
			maps.Copy(excluded, ids)
		}
		if err := addSenderIDs("excluded_sender_ids", "NOT IN", excluded); err != nil {
			return nil, false, err
		}
	}
	if req.Filter.SenderDomain != "" {
		filterWhere += " AND " + search.SenderDomainCondition(":sender_domain", b.senderEligibility())
		senderArgs = append(senderArgs, sql.Named("sender_domain", req.Filter.SenderDomain))
	}
	embeddingFreshSQL := ""
	if b.policyStore != nil {
		embeddingFreshSQL = `AND EXISTS (
			SELECT 1 FROM messages m
			 WHERE m.id = ve.message_id
			   AND ve.embedding_revision = m.embedding_revision
		)`
	}
	var accountArgs []any
	if clauses := search.AccountScopeConditionsBound(req.Filter.AccountScopes, "m", func(v any) string {
		name := fmt.Sprintf("account_scope_%d", len(accountArgs))
		accountArgs = append(accountArgs, sql.Named(name, v))
		return ":" + name
	}); len(clauses) > 0 {
		filterWhere += " AND " + strings.Join(clauses, " AND ")
	}
	var excludeArgs []any
	exclude := req.Filter.Exclude
	exclude.SenderTerms = nil // resolved above
	if !exclude.IsEmpty() {
		if clauses := b.buildSQLiteExclusionClauses(exclude, func(v any) string {
			name := fmt.Sprintf("exclude_%d", len(excludeArgs))
			excludeArgs = append(excludeArgs, sql.Named(name, v))
			return ":" + name
		}); len(clauses) > 0 {
			filterWhere += " AND " + strings.Join(clauses, " AND ")
		}
	}

	// buildQuery interpolates a fresh query string for a given chunkK (or
	// exact direct L2 scoring when directDistance is true), so the widening
	// loop below can re-issue the fused CTE with a growing ANN over-fetch
	// and fall back to exact direct scoring when vec0's KNN chunk cap leaves
	// the requested ANN message pool incomplete.
	buildQuery := func(currentChunkK int, directDistance bool) string {
		annChunksCTE := fmt.Sprintf(`
    SELECT ve.message_id, MIN(v.distance) AS vec_dist
      FROM %s v
      JOIN vec.embeddings ve ON ve.embedding_id = v.embedding_id
     WHERE :query_vec IS NOT NULL
       AND v.generation_id = :gen
       AND v.embedding_id IN (
            SELECT ve.embedding_id FROM vec.embeddings ve
             WHERE ve.generation_id = :gen
               AND ve.message_id IN (SELECT id FROM filtered)
               %s
       )
       AND v.embedding MATCH :query_vec
       AND k = %d
     GROUP BY ve.message_id`, vecTable, embeddingFreshSQL, currentChunkK)
		if directDistance {
			annChunksCTE = fmt.Sprintf(`
    SELECT ve.message_id, MIN(vec_distance_L2(v.embedding, :query_vec)) AS vec_dist
      FROM vec.embeddings ve
      JOIN %s v ON v.embedding_id = ve.embedding_id
     WHERE :query_vec IS NOT NULL
       AND ve.generation_id = :gen
       AND v.generation_id = :gen
       AND ve.message_id IN (SELECT id FROM filtered)
       %s
     GROUP BY ve.message_id
     ORDER BY vec_dist ASC, ve.message_id ASC
     LIMIT %d`, vecTable, embeddingFreshSQL, kPlus1)
		}
		return fmt.Sprintf(`
WITH
  filtered AS (
    SELECT m.id
      FROM messages m
     WHERE %s
  ),
  bm25 AS (
    SELECT fts.rowid AS message_id,
           fts.rank AS bm25_raw,
           ROW_NUMBER() OVER (ORDER BY fts.rank) AS rnk
      FROM messages_fts fts
      JOIN filtered f ON f.id = fts.rowid
     WHERE :fts_query IS NOT NULL AND messages_fts MATCH :fts_query
     ORDER BY fts.rank
     LIMIT %d
  ),
  bm25_used AS (
    SELECT * FROM bm25 WHERE rnk <= %d
  ),
  ann_chunks AS (%s
  ),
  ann AS (
    SELECT message_id, vec_dist,
           ROW_NUMBER() OVER (ORDER BY vec_dist, message_id) AS rnk
      FROM ann_chunks
  ),
  ann_used AS (
    SELECT * FROM ann WHERE rnk <= %d
  ),
  fused AS (
    SELECT COALESCE(b.message_id, v.message_id) AS message_id,
           COALESCE(1.0 / (:rrf_k + b.rnk), 0.0) +
           COALESCE(1.0 / (:rrf_k + v.rnk), 0.0) AS rrf_score,
           b.bm25_raw AS bm25_score,
           CASE WHEN v.vec_dist IS NULL THEN NULL ELSE 1.0 - v.vec_dist END AS vector_score
      FROM bm25_used b
      FULL OUTER JOIN ann_used v USING (message_id)
  ),
  retained AS (
    SELECT message_id FROM fused
    UNION SELECT value FROM json_each(:retained_vector_ids)
  )
SELECT message_id, rrf_score, bm25_score, vector_score,
       (SELECT COUNT(*) FROM bm25) AS bm25_pool_size,
       (SELECT COUNT(*) FROM ann)  AS ann_pool_size,
       CASE WHEN :requested_limit >= (SELECT COUNT(*) FROM retained) THEN
         (CASE WHEN (SELECT COUNT(*) FROM bm25) > %d THEN EXISTS (
           SELECT 1 FROM messages_fts fts JOIN filtered f ON f.id = fts.rowid
            WHERE :fts_query IS NOT NULL AND messages_fts MATCH :fts_query
              AND fts.rowid NOT IN (SELECT message_id FROM retained)
         ) ELSE 0 END) OR (CASE WHEN (SELECT COUNT(*) FROM ann) > %d OR :vector_overflow THEN EXISTS (
           SELECT 1 FROM vec.embeddings e
            WHERE e.generation_id = :gen AND e.message_id IN (SELECT id FROM filtered)
              AND e.message_id NOT IN (SELECT message_id FROM retained)
         ) ELSE 0 END)
       ELSE 0 END AS candidate_omitted
  FROM (SELECT 1) LEFT JOIN fused ON TRUE
 ORDER BY rrf_score DESC, message_id ASC
 LIMIT :limit
`, filterWhere, kPlus1, req.KPerSignal, annChunksCTE, req.KPerSignal, req.KPerSignal, req.KPerSignal)
	}

	var queryVecArg any
	if req.QueryVec != nil {
		queryVecArg = float32SliceBlob(req.QueryVec)
	}
	var ftsArg any
	if len(req.FTSTerms) > 0 {
		// Render the dialect-neutral terms into the FTS5 MATCH arg
		// (quoted, prefix-* terms). nil ftsArg → the CTE's
		// `:fts_query IS NOT NULL` guard skips the BM25 leg.
		arg := sqldialect.SQLiteFTSExpr(req.FTSTerms, " OR ")
		var phrases []string
		for _, term := range req.FTSTerms {
			if len(strings.Fields(term)) > 1 {
				phrases = append(phrases, term)
			}
		}
		if required := sqldialect.SQLiteFTSExpr(phrases, " AND "); required != "" {
			arg = required + " AND (" + arg + ")"
		}
		ftsArg = arg
	}

	// When the subject boost is active, the SQL LIMIT must not cut
	// boost-eligible candidates out of the result set before Go can
	// re-rank them. SubjectBoost is configurable and unbounded, so a
	// fixed multiple of req.Limit isn't enough — a sufficiently large
	// boost can promote a hit from anywhere in the candidate pool.
	//
	// Fetch the entire `fused` row set instead. `fused` is the FULL
	// OUTER JOIN of bm25_used and ann_used, each capped at KPerSignal,
	// so it has at most 2 × KPerSignal rows regardless of how big the
	// underlying corpus is. Asking for that many gives the boost the
	// full candidate pool to reorder before Go trims to req.Limit.
	sqlLimit := req.Limit
	boostActive := req.SubjectBoost > 1.0 && len(req.SubjectTerms) > 0
	if boostActive {
		// max() ensures we never under-fetch the requested page.
		sqlLimit = max(2*req.KPerSignal, req.Limit)
	}

	// Filter-only named args feed both the chunk-ceiling pre-query
	// and the main fused query. The split keeps the ceiling query
	// from binding fts_query / query_vec / rrf_k / limit (none of
	// which it references) — the go-sqlite3 driver rejects extra
	// named binds when its placeholder count check fails.
	filterArgs := []any{
		sql.Named("message_ids", messageIDs),
		sql.Named("source_ids", sourceIDs),
	}
	if conversationIDs.Valid {
		filterArgs = append(filterArgs, sql.Named("conversation_ids", conversationIDs))
	}
	if hasMessageType {
		filterArgs = append(filterArgs, sql.Named("message_types", messageTypes))
	}
	filterArgs = append(filterArgs,
		sql.Named("message_type_filter", len(req.Filter.MessageTypes) > 0),
		sql.Named("include_legacy_email", includeLegacyEmail),
		sql.Named("has_attachment", hasAttachment),
		sql.Named("after", after),
		sql.Named("before", before),
		sql.Named("larger_than", largerThan),
		sql.Named("smaller_than", smallerThan),
		sql.Named("subject_patterns", subjectPatterns),
		sql.Named("gen", int64(req.Generation)),
	)
	if hasListID {
		filterArgs = append(filterArgs,
			sql.Named("list_id", exactListID),
			sql.Named("list_id_patterns", listIDPatterns),
			sql.Named("list_id_exact_groups", exactListIDGroups),
		)
	}
	if filenameSQL != "" {
		filterArgs = append(filterArgs, sql.Named("filename_patterns", filenamePatterns))
	}

	filterArgs = append(filterArgs, senderGroupArgs...)
	filterArgs = append(filterArgs, senderArgs...)
	filterArgs = append(filterArgs, senderExactGroupArgs...)
	filterArgs = append(filterArgs, recipientAnyGroupArgs...)
	filterArgs = append(filterArgs, toGroupArgs...)
	filterArgs = append(filterArgs, ccGroupArgs...)
	filterArgs = append(filterArgs, bccGroupArgs...)
	filterArgs = append(filterArgs, labelGroupArgs...)
	filterArgs = append(filterArgs, accountArgs...)
	filterArgs = append(filterArgs, excludeArgs...)

	// Two ceilings bound the widening loop. The generation-wide
	// chunkCeiling is the hard upper bound on currentChunkK so the
	// loop terminates even when the BM25/ANN signals disagree
	// completely. The filteredMessageCeiling is an early-exit:
	// once the ANN pool covers every filtered message with at
	// least one chunk, no further iteration can introduce a new
	// message (a chunk fetched at higher rank has a worse distance
	// than what's already in MIN(v.distance) per message, so neither
	// the pool's membership nor its rankings can change). Without
	// this early exit, a tight filter that matches a handful of
	// messages drives the loop all the way to chunkCeiling doing
	// wasted ANN+JOIN work on every pass.
	var chunkCeiling, filteredMessageCeiling int
	if req.QueryVec != nil {
		if err := b.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM embeddings WHERE generation_id = ?`,
			int64(req.Generation)).Scan(&chunkCeiling); err != nil {
			return nil, false, fmt.Errorf("lookup chunk count: %w", err)
		}
		ceilingSQL := fmt.Sprintf(`
			SELECT COUNT(DISTINCT ve.message_id) FROM vec.embeddings ve
			 WHERE ve.generation_id = :gen
			   AND ve.message_id IN (
			       SELECT m.id FROM messages m WHERE %s
			   )`, filterWhere)
		if err := conn.QueryRowContext(ctx, ceilingSQL, filterArgs...).Scan(&filteredMessageCeiling); err != nil {
			return nil, false, fmt.Errorf("lookup filtered message count: %w", err)
		}
	}

	// Query-specific named args: only the main fused query
	// references these. Concatenated onto filterArgs at the end so
	// both args slices share storage for the filter-side names.
	retainedIDs, err := idsToJSON(omission.vectorIDs)
	if err != nil {
		return nil, false, fmt.Errorf("encode retained vector IDs: %w", err)
	}
	args := make([]any, 0, len(filterArgs)+7)
	args = append(args, filterArgs...)
	args = append(args,
		sql.Named("fts_query", ftsArg),
		sql.Named("query_vec", queryVecArg),
		sql.Named("rrf_k", req.RRFK),
		sql.Named("limit", sqlLimit),
		sql.Named("retained_vector_ids", retainedIDs),
		sql.Named("vector_overflow", omission.vectorOverflow),
		sql.Named("requested_limit", omission.requestedLimit),
	)

	// Loop the fused query with growing chunkK until either the ANN
	// pool covers req.KPerSignal+1 distinct messages (so saturation
	// detection on the ANN side is accurate) or the chunk fetch
	// reaches the filtered chunk ceiling. Without this loop, a query
	// whose top chunks pile up onto a few long messages collapses to
	// far fewer than KPerSignal distinct vector candidates and the
	// caller sees an under-populated ANN pool even when more
	// matching messages exist further down the chunk-distance
	// ordering. Bounded by chunkCeiling so the loop always
	// terminates; usually fires once.
	var (
		hits         []vector.FusedHit
		bm25PoolSize int
		annPoolSize  int
	)
	// runFusedQuery executes one widening iteration. It is a closure so
	// that `defer rows.Close()` runs at the end of each iteration rather
	// than accumulating until FusedSearch returns (the loop reuses a
	// fresh *sql.Rows on every pass).
	runFusedQuery := func(directDistance bool) error {
		query := buildQuery(chunkK, directDistance)
		rows, err := conn.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("fused query: %w", err)
		}
		defer func() { _ = rows.Close() }()

		hits = hits[:0]
		// bm25_pool_size and ann_pool_size are correlated subqueries
		// that evaluate to the same value on every row of the result.
		// We only need them once, so capture from the first row.
		// A metadata-only row preserves omission evidence when the lexical
		// leg is empty and fuseSignals supplied retained vector identities.
		bm25PoolSize, annPoolSize = 0, 0
		poolSizeRead := false
		for rows.Next() {
			var h vector.FusedHit
			var messageID sql.NullInt64
			var rrfScore sql.NullFloat64
			var bm, vec sql.NullFloat64
			var bmPool, annPool int
			if err := rows.Scan(&messageID, &rrfScore, &bm, &vec, &bmPool, &annPool, &omission.omitted); err != nil {
				return fmt.Errorf("scan fused hit: %w", err)
			}
			if !poolSizeRead {
				bm25PoolSize = bmPool
				annPoolSize = annPool
				poolSizeRead = true
			}
			if !messageID.Valid {
				continue
			}
			h.MessageID, h.RRFScore = messageID.Int64, rrfScore.Float64
			h.BM25Score = math.NaN()
			if bm.Valid {
				h.BM25Score = bm.Float64
			}
			h.VectorScore = math.NaN()
			if vec.Valid {
				h.VectorScore = vec.Float64
			}
			hits = append(hits, h)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate fused hits: %w", err)
		}
		return nil
	}

	useDirectDistance := req.QueryVec != nil && kPlus1 > knnLimit && filteredMessageCeiling > knnLimit
	for {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		if err := runFusedQuery(useDirectDistance); err != nil {
			return nil, false, err
		}
		if useDirectDistance {
			break
		}

		// Decide whether to widen. Only the ANN side benefits — the
		// BM25 side is per-message-rowid and never collapses.
		// Stop when the ANN pool covered req.KPerSignal+1 distinct
		// messages (so saturation is observable), when the ANN
		// pool has reached the filtered-message ceiling (no further
		// iteration can introduce a new filtered message), when
		// there's no query vector to widen for, or when we've
		// fetched the whole chunk corpus.
		if req.QueryVec == nil ||
			annPoolSize >= kPlus1 ||
			annPoolSize >= filteredMessageCeiling ||
			chunkK >= chunkCeiling {
			break
		}
		if chunkK >= knnLimit {
			// vec0 KNN cannot fetch more than knnLimit chunks, yet the ANN
			// pool is still incomplete. Fall back to exact direct L2 scoring
			// over the filtered embeddings so RRF ranking, pagination,
			// saturation, and candidate-omission reporting stay exact.
			useDirectDistance = true
			continue
		}
		next := min(chunkK*2, chunkCeiling, knnLimit)
		if next == chunkK {
			useDirectDistance = true
			continue
		}
		chunkK = next
	}

	if boostActive {
		b.applySubjectBoost(ctx, hits, req.SubjectTerms, req.SubjectBoost)
		// Trim the over-fetched candidate pool back to the requested
		// limit once boost-aware ordering is final.
		if len(hits) > req.Limit {
			hits = hits[:req.Limit]
		}
	}
	// Saturated if either CTE returned more than KPerSignal rows — the
	// extra "K+1 probe" slot was filled. When there are no fused rows
	// there's no sampled pool_size to read, so report not-saturated by
	// convention.
	saturated := bm25PoolSize > req.KPerSignal || annPoolSize > req.KPerSignal
	return hits, saturated, nil
}

// senderTermMessageIDs returns the ids of messages that match one from: value.
func (b *Backend) senderTermMessageIDs(ctx context.Context, conn *sql.DB, term string) (map[int64]struct{}, error) {
	matching, args := search.SenderMatching(term, (&store.SQLiteDialect{}).UnicodeLowerExpression,
		"messages", "message_recipients", "participants", nil, b.senderEligibility())
	rows, err := conn.QueryContext(ctx, matching, args...)
	if err != nil {
		return nil, fmt.Errorf("resolve sender filter: %w", err)
	}
	defer func() { _ = rows.Close() }()
	ids := make(map[int64]struct{})
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan sender filter match: %w", err)
		}
		ids[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate sender filter matches: %w", err)
	}
	return ids, nil
}

// openFusedConn opens a fresh connection to the main msgvault.db with
// vectors.db ATTACHed under the alias "vec". Caller must Close it.
func (b *Backend) openFusedConn(ctx context.Context) (*sql.DB, error) {
	if b.mainPath == "" {
		return nil, errors.New("FusedSearch requires MainPath in Options")
	}
	mainDSN, err := normalizeFusedMainDSN(b.mainPath)
	if err != nil {
		return nil, err
	}
	conn, err := sql.Open(DriverName(), mainDSN)
	if err != nil {
		return nil, fmt.Errorf("open main for fused: %w", err)
	}
	// SQLite ATTACH is per-connection; pin the pool to 1 so every
	// subsequent query reuses the attached connection.
	conn.SetMaxOpenConns(1)
	conn.SetMaxIdleConns(1)
	if _, err := conn.ExecContext(ctx, `ATTACH DATABASE ? AS vec`, b.path); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("attach vectors.db: %w", err)
	}
	return conn, nil
}

func normalizeFusedMainDSN(mainPath string) (string, error) {
	normalized, _, err := sqliteutil.ResolveDSN(mainPath)
	if err != nil {
		return "", fmt.Errorf("resolve main database path for fused search: %w", err)
	}
	return normalized, nil
}

// idsToJSON encodes an int64 slice as a JSON array for the json_each
// pattern used in the fused CTE. Returns a NULL NullString when the
// slice is empty, so the SQL can short-circuit with IS NULL.
func idsToJSON(ids []int64) (sql.NullString, error) {
	if len(ids) == 0 {
		return sql.NullString{}, nil
	}
	buf, err := json.Marshal(ids, json.Deterministic(true))
	if err != nil {
		return sql.NullString{}, fmt.Errorf("marshal ids: %w", err)
	}
	return sql.NullString{Valid: true, String: string(buf)}, nil
}

// stringsToJSON encodes a string slice as a JSON array for json_each filters.
func stringsToJSON(values []string) (sql.NullString, error) {
	if len(values) == 0 {
		return sql.NullString{}, nil
	}
	buf, err := json.Marshal(values, json.Deterministic(true))
	if err != nil {
		return sql.NullString{}, fmt.Errorf("marshal strings: %w", err)
	}
	return sql.NullString{Valid: true, String: string(buf)}, nil
}

func sqliteColumnExists(ctx context.Context, db *sql.DB, table, column string) (bool, error) {
	rows, err := db.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		return false, fmt.Errorf("inspect %s columns: %w", table, err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var cid int
		var name, typ string
		var notNull int
		var defaultValue any
		var pk int
		if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &pk); err != nil {
			return false, fmt.Errorf("scan %s columns: %w", table, err)
		}
		if name == column {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("iterate %s columns: %w", table, err)
	}
	return false, nil
}

// senderGroupClauses produces the SQL fragment and named args for
// repeated `from:` operators. Each group becomes its own clause
// AND'd together, and within a group the message satisfies it via a
// 'from' row in message_recipients whose participant_id is in the
// group (messages.sender_id is intentionally NOT consulted — see the
// inline note at the EXISTS clause below).
// Mirrors the existing SQLite search path in internal/store/api.go,
// which emits one EXISTS per `from:` token at the message level so
// a message with multiple `from` recipients can satisfy multiple
// tokens — e.g. `from:alice from:bob` matches a message whose
// `from` recipients are alice and bob, even though the message has
// only one sender_id.
func senderGroupClauses(groups [][]int64) (string, []any, error) {
	if len(groups) == 0 {
		return "", nil, nil
	}
	var sb strings.Builder
	args := make([]any, 0, len(groups))
	for i, ids := range groups {
		js, err := idsToJSON(ids)
		if err != nil {
			return "", nil, fmt.Errorf("encode sender_grp_%d: %w", i, err)
		}
		if !js.Valid {
			continue
		}
		paramName := fmt.Sprintf("sender_grp_%d", i)
		// Match solely against the 'from' recipient rows so repeated
		// from: groups stay coherent and align with the SQLite FTS
		// path (internal/store/api.go:327-336). Mixing sender_id with
		// recipient-row matches across different tokens would let the
		// vector path satisfy queries the SQLite path rejects.
		fmt.Fprintf(&sb, `
       AND EXISTS (
            SELECT 1 FROM message_recipients mr
             WHERE mr.message_id = m.id
               AND mr.recipient_type = 'from'
               AND mr.participant_id IN (SELECT value FROM json_each(:%s)))`,
			paramName)
		args = append(args, sql.Named(paramName, js))
	}
	return sb.String(), args, nil
}

// senderExactGroupClauses matches an exact structured sender against either
// the canonical from-recipient rows or messages.sender_id. The latter keeps
// WhatsApp/chat senders aligned with query.MessageFilter.
func senderExactGroupClauses(groups [][]int64) (string, []any, error) {
	if len(groups) == 0 {
		return "", nil, nil
	}
	var sb strings.Builder
	args := make([]any, 0, len(groups))
	for i, ids := range groups {
		js, err := idsToJSON(ids)
		if err != nil {
			return "", nil, fmt.Errorf("encode sender_exact_grp_%d: %w", i, err)
		}
		if !js.Valid {
			continue
		}
		paramName := fmt.Sprintf("sender_exact_grp_%d", i)
		fmt.Fprintf(&sb, `
       AND ((m.sender_id IN (SELECT value FROM json_each(:%[1]s)) AND %[2]s)
            OR EXISTS (
                SELECT 1 FROM message_recipients mr
                 WHERE mr.message_id = m.id
                   AND mr.recipient_type = 'from'
                   AND NOT mr.is_relayed
                   AND mr.participant_id IN (SELECT value FROM json_each(:%[1]s))))`, paramName, identityindex.RelayAbsentExpr("m.id", "message_recipients"))
		args = append(args, sql.Named(paramName, js))
	}
	return sb.String(), args, nil
}

// recipientAnyGroupClauses preserves the aggregate recipient dimension: one
// exact address may be present in any of the to, cc, or bcc roles.
func recipientAnyGroupClauses(groups [][]int64) (string, []any, error) {
	if len(groups) == 0 {
		return "", nil, nil
	}
	var sb strings.Builder
	args := make([]any, 0, len(groups))
	for i, ids := range groups {
		js, err := idsToJSON(ids)
		if err != nil {
			return "", nil, fmt.Errorf("encode recipient_any_grp_%d: %w", i, err)
		}
		if !js.Valid {
			continue
		}
		paramName := fmt.Sprintf("recipient_any_grp_%d", i)
		fmt.Fprintf(&sb, `
       AND EXISTS (
            SELECT 1 FROM message_recipients mr
             WHERE mr.message_id = m.id
               AND mr.recipient_type IN ('to', 'cc', 'bcc')
               AND mr.participant_id IN (SELECT value FROM json_each(:%s)))`, paramName)
		args = append(args, sql.Named(paramName, js))
	}
	return sb.String(), args, nil
}

// recipientGroupClauses produces the SQL fragment and named args for a
// repeated address operator (to/cc/bcc). Each group becomes its own
// EXISTS clause AND'd together, so a query like `to:alice to:bob`
// requires the message to have a 'to' recipient matching alice AND a
// 'to' recipient matching bob. Empty groups yields the empty string
// (no clause appended) so the field is unrestricted.
func recipientGroupClauses(recipientType string, groups [][]int64) (string, []any, error) {
	if len(groups) == 0 {
		return "", nil, nil
	}
	var sb strings.Builder
	args := make([]any, 0, len(groups))
	for i, ids := range groups {
		js, err := idsToJSON(ids)
		if err != nil {
			return "", nil, fmt.Errorf("encode %s_grp_%d: %w", recipientType, i, err)
		}
		// Skip if a group resolved to nil (BuildFilter substitutes
		// the no-match sentinel for empty groups, so this only fires
		// for callers constructing Filter directly with a nil entry).
		if !js.Valid {
			continue
		}
		paramName := fmt.Sprintf("%s_grp_%d", recipientType, i)
		fmt.Fprintf(&sb, `
       AND EXISTS (
             SELECT 1 FROM message_recipients mr
              WHERE mr.message_id = m.id
                AND mr.recipient_type = '%s'
                AND mr.participant_id IN (SELECT value FROM json_each(:%s)))`,
			recipientType, paramName)
		args = append(args, sql.Named(paramName, js))
	}
	return sb.String(), args, nil
}

// labelGroupClauses produces the SQL fragment and named args for
// repeated `label:` operators. Each group becomes its own EXISTS
// clause; the message must have a label in EVERY group. Mirrors
// recipientGroupClauses' shape so the SQL pattern is consistent.
func labelGroupClauses(groups [][]int64) (string, []any, error) {
	if len(groups) == 0 {
		return "", nil, nil
	}
	var sb strings.Builder
	args := make([]any, 0, len(groups))
	for i, ids := range groups {
		js, err := idsToJSON(ids)
		if err != nil {
			return "", nil, fmt.Errorf("encode label_grp_%d: %w", i, err)
		}
		if !js.Valid {
			continue
		}
		paramName := fmt.Sprintf("label_grp_%d", i)
		fmt.Fprintf(&sb, `
       AND EXISTS (
             SELECT 1 FROM message_labels ml
              WHERE ml.message_id = m.id
                AND ml.label_id IN (SELECT value FROM json_each(:%s)))`,
			paramName)
		args = append(args, sql.Named(paramName, js))
	}
	return sb.String(), args, nil
}

// applySubjectBoost multiplies the RRF score of each hit whose
// subject contains any of the supplied (already-lowercased) terms as
// a case-insensitive substring, then re-sorts hits by RRF score so
// the boosted entries float to the top. Sets SubjectBoosted=true on
// the hits that received the multiplier so callers (the API explain
// surface, MCP responses) can report it back to the user.
//
// Subjects are fetched in one batch query against the main DB; the
// fused query intentionally does not include them so we keep the
// CTE column shape stable. Failures in the subject lookup are
// logged-and-ignored — the hits remain in their pre-boost order
// rather than dropping the response.
func (b *Backend) applySubjectBoost(ctx context.Context, hits []vector.FusedHit, subjectTerms []string, boost float64) {
	if len(hits) == 0 || len(subjectTerms) == 0 || boost <= 1.0 {
		return
	}
	ids := make([]int64, len(hits))
	for i, h := range hits {
		ids[i] = h.MessageID
	}
	subjects, err := b.batchGetSubjects(ctx, ids)
	if err != nil {
		// Don't fail the whole search on a subject-lookup hiccup; the
		// caller will see unboosted scores and can retry.
		return
	}
	for i := range hits {
		subj := subjects[hits[i].MessageID]
		if subj == "" {
			continue
		}
		lower := strings.ToLower(subj)
		for _, term := range subjectTerms {
			if term == "" {
				continue
			}
			if strings.Contains(lower, term) {
				hits[i].RRFScore *= boost
				hits[i].SubjectBoosted = true
				break
			}
		}
	}
	// Re-sort by RRF DESC, message_id ASC so post-boost ordering
	// matches the SQL CTE's tiebreak rule.
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].RRFScore != hits[j].RRFScore {
			return hits[i].RRFScore > hits[j].RRFScore
		}
		return hits[i].MessageID < hits[j].MessageID
	})
}

// batchGetSubjects loads m.subject for the given ids in a single
// query, returning a map keyed by message_id. Missing or NULL
// subjects are absent from the map (or stored as ""), which the
// caller treats as "no subject to boost".
func (b *Backend) batchGetSubjects(ctx context.Context, ids []int64) (map[int64]string, error) {
	if len(ids) == 0 {
		return nil, nil //nolint:nilnil // empty input: no subjects to load and no error; callers range over the (nil) map
	}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	// Liveness is already enforced upstream in the `filtered` CTE used
	// for ranking; re-filtering here would silently drop the subject
	// for any hit whose row is soft-deleted between ranking and
	// hydration, leaving the caller with a ranked hit and an empty
	// subject. Hydrate whatever was ranked.
	q := fmt.Sprintf(`SELECT id, COALESCE(subject, '') FROM messages WHERE id IN (%s)`,
		strings.Join(placeholders, ","))
	rows, err := b.mainDB.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("batch get subjects: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make(map[int64]string, len(ids))
	for rows.Next() {
		var id int64
		var subj string
		if err := rows.Scan(&id, &subj); err != nil {
			return nil, fmt.Errorf("scan subject: %w", err)
		}
		out[id] = subj
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate subjects: %w", err)
	}
	return out, nil
}
