package hybrid

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"

	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
)

// Mode selects which signal(s) the engine runs.
type Mode string

const (
	// ModeFTS is the legacy FTS-only path. The engine rejects it because
	// the existing search path handles FTS directly.
	ModeFTS Mode = "fts"
	// ModeVector runs pure ANN search against the active generation.
	ModeVector Mode = "vector"
	// ModeHybrid runs fused BM25 + ANN via the FusingBackend capability.
	ModeHybrid Mode = "hybrid"
)

// SearchRequest is the caller-facing input to Engine.Search.
type SearchRequest struct {
	Mode         Mode
	FreeText     string
	FTSQuery     string // optional override; defaults to FreeText
	Filter       vector.Filter
	Limit        int
	SubjectTerms []string // lowercased terms for subject-boost check
	Explain      bool     // reserved for future use; no-op in this task
	// Rerank asks the engine to rescore top retrieval hits via Config.Rerank.
	Rerank bool
}

// ResultMeta returns engine-level metadata alongside the hit list.
type ResultMeta struct {
	Generation           vector.Generation
	PoolSaturated        bool
	CandidatePoolOmitted bool
	Accelerator          string
	ReturnedCount        int
	// QueryVector is the embedding of FreeText used for this search.
	// Callers use it to score within-message chunks without re-embedding.
	QueryVector []float32
	// QueryEmbeddingDuration and RetrievalDuration are bounded phase timings
	// for structured diagnostics; they contain no query or vector data.
	// FailedPhase names the phase ("generation", "embedding", "retrieval")
	// that returned an error so callers preserve timings on timeout/cancel.
	QueryEmbeddingDuration time.Duration
	RetrievalDuration      time.Duration
	FailedPhase            string
	Rerank                 RerankMeta
}

// EmbeddingClient embeds free-text queries. The engine uses it once per
// Search call.
type EmbeddingClient interface {
	EmbedQuery(ctx context.Context, text string) ([]float32, error)
}

type legacyEmbeddingClient interface {
	Embed(ctx context.Context, inputs []string) ([][]float32, error)
}

type legacyQueryAdapter struct{ client legacyEmbeddingClient }

func (a legacyQueryAdapter) EmbedQuery(ctx context.Context, text string) ([]float32, error) {
	vectors, err := a.client.Embed(ctx, []string{text})
	if err != nil {
		return nil, err
	}
	if len(vectors) != 1 {
		return nil, fmt.Errorf("embedder returned %d vectors, want 1", len(vectors))
	}
	return vectors[0], nil
}

// Config captures engine tuning knobs.
type Config struct {
	// ExpectedFingerprint is the "model:dimension" string the engine
	// checks against the active generation. If empty, the check is
	// skipped.
	ExpectedFingerprint string
	RRFK                int
	KPerSignal          int
	SubjectBoost        float64
	// Rebind converts ? placeholders to the driver's native form for the
	// participant/label lookup SQL that BuildFilter runs against mainDB.
	// Pass PostgreSQLDialect.Rebind on PG (pgx rejects bare ?); leave nil
	// (or SQLiteDialect.Rebind, which is identity) on SQLite.
	Rebind     func(string) string
	BuildScope vector.BuildScope
	// Rerank is the optional stage requests opt into with SearchRequest.Rerank.
	Rerank *RerankStage
}

// Engine orchestrates the generation check, query embedding, and fusion
// call for vector/hybrid search requests.
type Engine struct {
	backend vector.Backend
	mainDB  *sql.DB
	client  EmbeddingClient
	cfg     Config
}

// NewEngine wires a backend, main DB handle, embedding client, and
// configuration into an Engine.
func NewEngine(backend vector.Backend, mainDB *sql.DB, client any, cfg Config) *Engine {
	queryClient, ok := client.(EmbeddingClient)
	if !ok {
		if legacy, legacyOK := client.(legacyEmbeddingClient); legacyOK {
			queryClient = legacyQueryAdapter{client: legacy}
		}
	}
	return &Engine{backend: backend, mainDB: mainDB, client: queryClient, cfg: cfg}
}

// EmbedQuery embeds free text for within-message chunk scoring.
func (e *Engine) EmbedQuery(ctx context.Context, text string) ([]float32, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, errors.New("empty query")
	}
	vec, err := e.client.EmbedQuery(ctx, text)
	if err != nil {
		return nil, embedQueryError(err)
	}
	return vec, nil
}

// embedQueryError classifies a query-embedding failure. A deadline maps to
// ErrEmbeddingTimeout so HTTP/MCP can return a transient 503 instead of a
// generic 500: the handler timeout (default 60s) often fires before a cold
// local embedding endpoint responds. Any other failure except a canceled
// request maps to ErrEmbeddingUnavailable so callers can tell an endpoint
// outage from a retrieval or database error.
func embedQueryError(err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("embed query: %w: %w", vector.ErrEmbeddingTimeout, err)
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("embed query: %w", err)
	default:
		return fmt.Errorf("embed query: %w: %w", vector.ErrEmbeddingUnavailable, err)
	}
}

// BuildFilter resolves a parsed Gmail-syntax query into a vector.Filter
// against the engine's main DB. Convenience wrapper around the
// package-level BuildFilter so callers that already hold an *Engine
// don't need to plumb a *sql.DB separately.
func (e *Engine) BuildFilter(
	ctx context.Context,
	q *search.Query,
	structured ...query.MessageFilter,
) (vector.Filter, error) {
	filter, err := BuildFilter(ctx, store.ReadDBContext(ctx, e.mainDB), e.cfg.Rebind, q)
	if err != nil {
		return vector.Filter{}, err
	}
	for _, exact := range structured {
		if err := ApplyMessageFilter(ctx, store.ReadDBContext(ctx, e.mainDB), e.cfg.Rebind, &filter, exact); err != nil {
			return vector.Filter{}, err
		}
	}
	if sourcescope.Restricted(ctx) {
		ids := sourcescope.IDs(ctx)
		if len(ids) == 0 {
			filter.SourceIDs = []int64{noMatchSentinel}
		} else {
			intersectSourceIDs(&filter, ids)
		}
	}
	return filter, nil
}

// Search runs hybrid or vector mode. Resolves the active generation
// via vector.ResolveActiveForFingerprint, so callers get the full
// family of sentinel errors:
//
//   - ErrIndexStale: an active generation exists but its fingerprint
//     differs from the configured embedding settings.
//   - ErrIndexBuilding: no active yet, but a build is in progress.
//   - ErrNotEnabled: no generation at all (vector search unused).
//
// mode=fts is rejected with a clear error (legacy path handles it).
func (e *Engine) Search(ctx context.Context, req SearchRequest) ([]vector.FusedHit, ResultMeta, error) {
	return e.SearchWithRerankContext(ctx, ctx, req)
}

// SearchWithRerankContext runs retrieval under ctx and optional reranking under
// rerankCtx so callers with a shortened retrieval budget (such as mode=auto)
// do not prematurely cancel reranking after retrieval succeeds.
func (e *Engine) SearchWithRerankContext(ctx, rerankCtx context.Context, req SearchRequest) ([]vector.FusedHit, ResultMeta, error) {
	if !req.Rerank {
		return e.retrieve(ctx, req)
	}
	if e.cfg.Rerank == nil {
		return nil, ResultMeta{}, ErrRerankNotConfigured
	}
	limit := req.Limit
	if req.Mode == ModeVector {
		// Keep the vector candidate budget fixed across pages so approximate
		// search does not widen its pool and reshuffle the reranked prefix.
		if budget := max(e.cfg.KPerSignal, e.cfg.Rerank.window()); budget > 0 {
			req.Limit = budget
		}
	} else {
		req.Limit = max(req.Limit, e.cfg.Rerank.window())
	}
	hits, meta, err := e.retrieve(ctx, req)
	if err != nil {
		return nil, ResultMeta{}, err
	}
	if rerankCtx == nil {
		rerankCtx = ctx
	}
	return e.applyRerank(rerankCtx, req.FreeText, hits, limit, meta)
}

func (e *Engine) retrieve(ctx context.Context, req SearchRequest) ([]vector.FusedHit, ResultMeta, error) {
	if req.Mode == ModeFTS {
		return nil, ResultMeta{}, errors.New("mode=fts should be handled by the legacy engine")
	}
	if req.Mode != ModeVector && req.Mode != ModeHybrid {
		return nil, ResultMeta{}, fmt.Errorf("unknown mode %q", req.Mode)
	}
	if err := vector.ValidateFilter(req.Filter); err != nil {
		return nil, ResultMeta{}, err
	}

	active, err := vector.ResolveActiveForFingerprint(ctx, e.backend, e.cfg.ExpectedFingerprint)
	if err != nil {
		return nil, ResultMeta{FailedPhase: "generation"}, err
	}
	if err := e.validateBuildScope(req.Filter); err != nil {
		return nil, ResultMeta{Generation: active, FailedPhase: "generation"}, err
	}

	if req.FreeText == "" {
		return nil, ResultMeta{}, errors.New("empty query")
	}

	embeddingStarted := time.Now()
	queryVec, err := e.client.EmbedQuery(ctx, req.FreeText)
	embeddingDuration := time.Since(embeddingStarted)
	if err != nil {
		return nil, ResultMeta{
			Generation:             active,
			QueryEmbeddingDuration: embeddingDuration,
			FailedPhase:            "embedding",
		}, embedQueryError(err)
	}
	if req.Mode == ModeVector {
		retrievalStarted := time.Now()
		var hits []vector.Hit
		var searchMeta vector.SearchMetadata
		if backend, ok := e.backend.(vector.MetadataSearchingBackend); ok {
			hits, searchMeta, err = backend.SearchWithMetadata(ctx, active.ID, queryVec, req.Limit, req.Filter)
		} else {
			hits, err = e.backend.Search(ctx, active.ID, queryVec, req.Limit, req.Filter)
			searchMeta.PoolSaturated = len(hits) >= req.Limit
		}
		retrievalDuration := time.Since(retrievalStarted)
		if err != nil {
			return nil, ResultMeta{
				Generation:             active,
				Accelerator:            searchMeta.Accelerator,
				QueryEmbeddingDuration: embeddingDuration,
				RetrievalDuration:      retrievalDuration,
				FailedPhase:            "retrieval",
			}, fmt.Errorf("vector search: %w", err)
		}
		fused := vectorHitsToFused(hits)
		return fused, ResultMeta{
			Generation:             active,
			ReturnedCount:          len(fused),
			PoolSaturated:          searchMeta.PoolSaturated,
			Accelerator:            searchMeta.Accelerator,
			QueryVector:            queryVec,
			QueryEmbeddingDuration: embeddingDuration,
			RetrievalDuration:      retrievalDuration,
		}, nil
	}

	// ModeHybrid: prefer FusingBackend.
	fb, ok := e.backend.(vector.FusingBackend)
	if !ok {
		return nil, ResultMeta{}, errors.New("hybrid mode requires a FusingBackend; non-fusing fallback not wired in MVP")
	}
	// FusedRequest.FTSTerms carries dialect-neutral, already-tokenized
	// and punctuation-filtered terms (see vector.FusedRequest); each
	// backend renders them through its own query dialect's BuildFTSTerm,
	// so PG and SQLite prefix-match the SAME term set instead of one
	// backend consuming the other's pre-built FTS5 expression. We
	// tokenize FreeText here (strings.Fields + drop punctuation-only
	// terms the FTS5 tokenizer would discard); an empty result skips the
	// BM25 leg (vector-only) rather than dispatching a malformed query.
	// An explicit FTSQuery override is also tokenized, never passed
	// through verbatim. Tokenizing here is what neutralizes FTS5/tsquery
	// metacharacters in a natural-language query (",", "?", ...) before
	// they reach either backend's parser (issue #366). Only the hybrid
	// path needs this: --mode fts sanitizes via Store.SearchMessages and
	// --mode vector has no BM25 branch at all.
	terms := ftsTerms(req.FreeText)
	if req.FTSQuery != "" {
		terms = ftsTerms(req.FTSQuery)
	}
	kPerSignal := e.cfg.KPerSignal
	if req.Rerank && e.cfg.Rerank != nil && kPerSignal > 0 {
		// Keep retrieval depth fixed across pages so pagination past the rerank
		// window never expands KPerSignal and reshuffles fused rankings.
		kPerSignal = max(kPerSignal, e.cfg.Rerank.window())
	}
	fReq := vector.FusedRequest{
		FTSTerms:     terms,
		QueryVec:     queryVec,
		Generation:   active.ID,
		KPerSignal:   kPerSignal,
		Limit:        req.Limit,
		RRFK:         e.cfg.RRFK,
		SubjectBoost: e.cfg.SubjectBoost,
		SubjectTerms: req.SubjectTerms,
		Filter:       req.Filter,
	}
	retrievalStarted := time.Now()
	hits, searchMeta, err := fb.FusedSearch(ctx, fReq)
	retrievalDuration := time.Since(retrievalStarted)
	if err != nil {
		return nil, ResultMeta{
			Generation:             active,
			Accelerator:            searchMeta.Accelerator,
			QueryEmbeddingDuration: embeddingDuration,
			RetrievalDuration:      retrievalDuration,
			FailedPhase:            "retrieval",
		}, fmt.Errorf("fused search: %w", err)
	}
	return hits, ResultMeta{
		Generation:             active,
		ReturnedCount:          len(hits),
		PoolSaturated:          searchMeta.PoolSaturated,
		CandidatePoolOmitted:   searchMeta.CandidatePoolOmitted,
		Accelerator:            searchMeta.Accelerator,
		QueryVector:            queryVec,
		QueryEmbeddingDuration: embeddingDuration,
		RetrievalDuration:      retrievalDuration,
	}, nil
}

func (e *Engine) validateBuildScope(filter vector.Filter) error {
	return ValidateBuildScope(e.cfg.BuildScope, filter)
}

// ValidateBuildScope rejects filters that cannot safely answer from a scoped
// embedding index. A non-empty build scope only covers those message types, so
// callers must make the query scope explicit and compatible before running ANN.
func ValidateBuildScope(buildScope vector.BuildScope, filter vector.Filter) error {
	// Only the message-type dimension is validated. A source-scoped index
	// simply has no vectors for out-of-scope accounts and hybrid search
	// degrades to the BM25 signal for them — rejecting those queries would
	// break ordinary unfiltered search against a partially-embedded corpus.
	scope := vector.NewBuildScope(buildScope.MessageTypes, nil)
	if scope.IsEmpty() {
		return nil
	}
	if len(filter.MessageTypes) == 0 {
		return fmt.Errorf("%w: index is scoped to message_type=%s; add a matching message_type filter",
			vector.ErrIndexScopeMismatch, strings.Join(scope.MessageTypes, ","))
	}
	if !scope.AllowsMessageTypes(filter.MessageTypes) {
		return fmt.Errorf("%w: index is scoped to message_type=%s, query requested message_type=%s",
			vector.ErrIndexScopeMismatch,
			strings.Join(scope.MessageTypes, ","),
			strings.Join(vector.NewBuildScope(filter.MessageTypes, nil).MessageTypes, ","))
	}
	return nil
}

// vectorHitsToFused wraps pure-vector hits in the FusedHit schema.
// BM25Score and RRFScore are both set to math.NaN(): "not present in
// this signal." Pure vector mode never applies Reciprocal Rank Fusion
// (there's only one signal to fuse), so reporting an RRF score would
// be a lie. Renderers and explain output already treat NaN as "skip
// this column," so the breakdown will show vector_score only.
func vectorHitsToFused(hits []vector.Hit) []vector.FusedHit {
	out := make([]vector.FusedHit, len(hits))
	for i, h := range hits {
		out[i] = vector.FusedHit{
			MessageID:   h.MessageID,
			BM25Score:   math.NaN(),
			VectorScore: h.Score,
			RRFScore:    math.NaN(),
		}
	}
	return out
}

// ftsTerms turns a raw free-text query into the dialect-neutral term
// slice for the hybrid BM25 branch, mirroring the --mode fts path
// (Store.SearchMessages → strings.Fields): each whitespace-separated
// term is kept verbatim, except terms the FTS5/tsquery tokenizers would
// drop entirely (punctuation-only) are skipped. Returns nil when
// nothing usable remains, which the fused query treats as "skip BM25"
// (vector-only) rather than dispatching a malformed query. Each backend
// renders these raw terms through its own query dialect's BuildFTSTerm,
// which quote-escapes / lexeme-splits them — that is what neutralizes
// embedded metacharacters like "," and "?" per backend (#366).
func ftsTerms(freeText string) []string {
	terms := strings.Fields(freeText)
	kept := terms[:0]
	for _, t := range terms {
		if hasFTSToken(t) {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		return nil
	}
	return kept
}

// hasFTSToken reports whether s contains a rune the default FTS5
// tokenizer (unicode61) emits as part of a token — a Unicode letter or
// digit. Punctuation-only terms tokenize to nothing, so a MATCH built
// from them is a syntax error; callers drop them. Mirrors the helper of
// the same name in internal/store (the two packages keep parallel
// minimal abstractions rather than share a dependency).
func hasFTSToken(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}
