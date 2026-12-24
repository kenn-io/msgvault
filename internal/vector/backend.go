package vector

import (
	"context"
	"errors"
	"time"

	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/search"
)

// GenerationID identifies one index generation.
type GenerationID int64

// DocumentInput preserves one document boundary around its ordered embedding
// inputs. Providers may partially complete only a leading document prefix.
type DocumentInput struct {
	Chunks []string
}

// DocumentEmbedder embeds documents in one or more provider requests and
// returns the completed leading document prefix with any error.
type DocumentEmbedder interface {
	EmbedDocuments(ctx context.Context, documents []DocumentInput) ([][][]float32, error)
}

// DocumentRequestEmbedder reports each packed request before dispatch and after completion.
type DocumentRequestEmbedder interface {
	DocumentEmbedder
	EmbedDocumentRequests(ctx context.Context, documents []DocumentInput, started func(first, count int), completed DocumentRequestFunc) error
}

// DocumentRequestFunc receives one completed provider request: the index of
// its first document and its documents' vectors. An error stops the requests
// that remain.
type DocumentRequestFunc func(first int, vectors [][][]float32) error

// EmbedDocumentRequests calls started before dispatch, then passes each response to completed
// before the next request is sent, so the caller can save it first. A
// provider that does not expose its requests reports its completed prefix once.
func EmbedDocumentRequests(
	ctx context.Context, embedder DocumentEmbedder, documents []DocumentInput, started func(first, count int), completed DocumentRequestFunc,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if jobctx.PreemptionRequested(ctx) {
		return jobctx.ErrYieldedToWaiter
	}
	if requests, ok := embedder.(DocumentRequestEmbedder); ok {
		return requests.EmbedDocumentRequests(ctx, documents, started, completed)
	}
	if started != nil {
		started(0, len(documents))
	}
	vectors, err := embedder.EmbedDocuments(ctx, documents)
	if len(vectors) > 0 {
		if completedErr := completed(0, vectors); completedErr != nil {
			return errors.Join(completedErr, err)
		}
	}
	return err
}

// SourceBasis identifies the source text used for chunk offsets.
type SourceBasis uint8

const (
	// SourceBasisSubjectBody is the ordinary subject-prefix-plus-body source.
	// It is zero so existing Chunk and ChunkHit values keep their meaning.
	SourceBasisSubjectBody SourceBasis = iota
	// SourceBasisBody is the body-only source used by contextual documents.
	SourceBasisBody
)

// DocumentState describes whether a document key currently owns message
// vectors or records a completed tombstone publication.
type DocumentState string

const (
	DocumentCurrent    DocumentState = "current"
	DocumentTombstoned DocumentState = "tombstoned"
)

// DocumentPublication is the complete desired state for one semantic
// document. Members are ordered and must be unique within the whole scope
// publication.
type DocumentPublication struct {
	Key            string
	Kind           string
	Revision       string
	SourceSequence int64
	Members        []int64
	// PreserveVectors reuses the current persisted vectors only when the
	// document key, kind, revision, scope, and ordered members still match.
	PreserveVectors bool
}

// DocumentScopePublication is the complete desired state for one affected
// scope inside a bounded publication batch.
type DocumentScopePublication struct {
	ScopeKey       string
	SourceSequence int64
	Documents      []DocumentPublication
	Chunks         []Chunk
	// FenceOnly advances the scope source-sequence fence only when the
	// current document revisions and memberships still match Documents.
	// It preserves vectors and returns ErrDocumentFenceChanged on a mismatch.
	FenceOnly bool
}

// DocumentRecord is the durable publication ledger row plus its ordered
// current membership. Tombstoned records have an empty Members slice.
type DocumentRecord struct {
	GenerationID      GenerationID
	Key               string
	Kind              string
	ScopeKey          string
	State             DocumentState
	PublishedRevision string
	SourceSequence    int64
	Members           []int64
}

// DocumentProgress contains vector-side cursors used by contextual change
// draining and resumable reconciliation.
type DocumentProgress struct {
	ChangeSequence  int64
	ReconcileCursor string
	JournalCursor   string
}

// DocumentPublisher atomically publishes every replacement document and
// tombstone for one affected scope or one bounded scope batch. Implementations
// enforce one current document owner for each (generation, message) pair.
type DocumentPublisher interface {
	PublishScope(ctx context.Context, gen GenerationID, scopeKey string, sourceSequence int64, docs []DocumentPublication, chunks []Chunk) error
	PublishScopes(ctx context.Context, gen GenerationID, scopes []DocumentScopePublication) error
	GetDocument(ctx context.Context, gen GenerationID, key string) (DocumentRecord, error)
	ListDocumentsForScope(ctx context.Context, gen GenerationID, scopeKey string) ([]DocumentRecord, error)
	ListDocumentsAfter(ctx context.Context, gen GenerationID, afterKey string, limit int) ([]DocumentRecord, error)
	GetDocumentProgress(ctx context.Context, gen GenerationID) (DocumentProgress, error)
	AdvanceDocumentChangeWatermark(ctx context.Context, gen GenerationID, sequence int64) error
	SetDocumentReconcileCursor(ctx context.Context, gen GenerationID, cursor string) error
	SetDocumentJournalCursor(ctx context.Context, gen GenerationID, cursor string) error
	ResetDocumentReconcileCursor(ctx context.Context, gen GenerationID) error
}

// DocumentJournalRetention reports the oldest source-journal watermark still
// needed by an active or building contextual generation. When tracked is
// false, no live contextual generation has durable document progress.
type DocumentJournalRetention interface {
	MinimumDocumentChangeWatermark(ctx context.Context) (sequence int64, tracked bool, err error)
}

// DocumentJournalLifecycle atomically disables and prunes source mutation
// capture when no active or building contextual generation still owns durable
// document progress. Implementations recheck that predicate while holding the
// source journal lock so a starting contextual worker cannot lose mutations.
type DocumentJournalLifecycle interface {
	CleanupDocumentJournalIfUnused(ctx context.Context) error
}

// ConvergedGenerationActivator promotes a contextual generation only while
// the source journal still equals the sequence checked by the caller.
type ConvergedGenerationActivator interface {
	ActivateGenerationIfConverged(ctx context.Context, gen GenerationID, expectedSequence int64) error
}

// GenerationState is one of: building, active, retired.
type GenerationState string

const (
	GenerationBuilding GenerationState = "building"
	GenerationActive   GenerationState = "active"
	GenerationRetired  GenerationState = "retired"
)

// Generation describes an index generation — a complete corpus
// embedding under one model+dimension.
type Generation struct {
	ID        GenerationID
	Model     string
	Dimension int
	// Fingerprint is the opaque identifier supplied by the caller at
	// CreateGeneration time (typically Config.GenerationFingerprint(),
	// which folds the preprocessing policy into the model+dimension
	// pair). Callers compare equality only — do not parse it.
	Fingerprint  string
	State        GenerationState
	StartedAt    time.Time
	CompletedAt  *time.Time
	ActivatedAt  *time.Time
	MessageCount int64
}

// Chunk is a pre-computed embedding to persist in the index. A long
// message produces multiple chunks distinguished by ChunkIndex (0-based,
// dense, gap-free). Short messages produce exactly one chunk with
// ChunkIndex=0, which is the legacy single-vector behavior.
//
// Backends key vectors by (GenerationID, MessageID, ChunkIndex). Search
// returns at most one Hit per MessageID; if multiple chunks of the same
// message match, the backend keeps the best-scoring chunk and discards
// the rest. ChunkCharStart/ChunkCharEnd are 0-based offsets into the source
// text identified by SourceBasis and are stored for debugging only — search
// results do not currently surface "which chunk matched".
type Chunk struct {
	MessageID  int64
	ChunkIndex int
	Vector     []float32
	// EmbeddingRevision is the message-input revision captured before this
	// vector was built. Search compares it with the live archive revision so a
	// still-valid active-generation vector remains visible during a rebuild of
	// another generation.
	EmbeddingRevision int64
	SourceCharLen     int
	ChunkCharStart    int
	ChunkCharEnd      int
	SourceBasis       SourceBasis
	Truncated         bool
}

// Filter carries the structured filters pushed into both signal CTEs
// in hybrid search. Sender terms remain values; recipient addresses and labels
// resolve to IDs at the Go layer.
//
// SenderTerms require each from: value to match sender metadata. Other repeated
// operators use independent message-level requirements; ID groups are OR within
// each group and AND across groups.
//
//   - Sender/SenderExact/RecipientAny/To/Cc/Bcc/LabelGroups are AND-of-OR groups: each inner
//     slice is one search-token resolution (substring → matching IDs).
//     SenderGroups is at the message level too — multiple `from`
//     recipient rows on a single message can satisfy different tokens.
//     Matching is solely against `from` recipient rows in
//     message_recipients; messages.sender_id is intentionally NOT
//     consulted, mirroring the canonical FTS filter in
//     internal/store/api.go so the vector and SQLite paths agree.
//   - SubjectSubstrings match case-insensitively. All substrings must match.
//   - ListIDSubstrings each add one case-insensitive `m.list_id LIKE ?`
//     condition, ANDed together (all substrings must match).
//   - ListIDExactGroups are AND-of-OR case-insensitive exact membership groups.
//   - ListID restricts m.list_id by case-insensitive equality.
//   - MessageTypes restricts m.message_type by exact value.
//   - After/Before are half-open against m.sent_at:
//     `>= After` and `< Before`.
//   - LargerThan/SmallerThan compare against m.size_estimate.
type Filter struct {
	// AccountScopes intersect; each matches its addresses or unattributed rows.
	AccountScopes     []search.AccountScope
	ConversationScope search.ConversationScope

	MessageIDs         []int64   // exact bounded candidate population; empty = unrestricted
	SourceIDs          []int64   // from [server/sources].identifier; empty = no source filter
	ConversationIDs    []int64   // exact messages.conversation_id values; empty = unrestricted
	SenderTerms        []string  // each normalized from: value; message and participant metadata
	SenderDomain       string    // exact domain on a from row
	SenderGroups       [][]int64 // structured domain selections; AND across, OR within
	SenderExactGroups  [][]int64 // exact structured sender; from rows OR messages.sender_id
	RecipientAnyGroups [][]int64 // exact structured recipient; to/cc/bcc rows are OR'd
	ToGroups           [][]int64 // one inner slice per `to:` token; AND across, OR within
	CcGroups           [][]int64 // one inner slice per `cc:` token; AND across, OR within
	BccGroups          [][]int64 // one inner slice per `bcc:` token; AND across, OR within
	LabelGroups        [][]int64 // one inner slice per `label:` token; AND across, OR within
	HasAttachment      *bool
	After, Before      *time.Time
	TimedAfter         *time.Time
	TimedBefore        *time.Time
	LargerThan         *int64   // `larger:` — strictly greater than
	SmallerThan        *int64   // `smaller:` — strictly less than
	SubjectSubstrings  []string // one per `subject:` term (ANDed)
	FilenameSubstrings []string // ANDed literal attachment-name substrings
	ListIDSubstrings   []string // one per `list:` term (ANDed, literal substring)
	ListID             string   // exact structured List-Id; empty = unrestricted
	MessageTypes       []string // exact m.message_type values; empty = unrestricted

	ListIDExactGroups [][]string // exact structured groups (AND across, OR within)

	// Exclude holds negated criteria from leading '-' search syntax.
	Exclude FilterExclusions
}

// FilterExclusions holds negated filter criteria ANDed as independent NOT
// predicates against the candidate message set.
type FilterExclusions struct {
	TextTerms          []string   // excluded FTS terms (-word, -"phrase")
	SenderTerms        []string   // excluded from: values
	ToGroups           [][]int64  // excluded to: participant ID groups
	CcGroups           [][]int64  // excluded cc: participant ID groups
	BccGroups          [][]int64  // excluded bcc: participant ID groups
	LabelGroups        [][]int64  // excluded label: ID groups
	HasAttachment      *bool      // -has:attachment
	After, Before      *time.Time // -after: / -before:
	LargerThan         *int64     // -larger:
	SmallerThan        *int64     // -smaller:
	SubjectSubstrings  []string   // -subject:
	FilenameSubstrings []string   // -filename:
	ListIDSubstrings   []string   // -list: / -list-id:
	AccountAddrs       []string   // -account:
	ReceivedAddrs      []string   // -received:
	ConversationIDs    []int64    // -conversation_id:
	MessageTypes       []string   // -message_type:
}

// IsEmpty reports whether no exclusion predicates are set.
func (e FilterExclusions) IsEmpty() bool {
	return len(e.TextTerms) == 0 &&
		len(e.SenderTerms) == 0 &&
		len(e.ToGroups) == 0 &&
		len(e.CcGroups) == 0 &&
		len(e.BccGroups) == 0 &&
		len(e.LabelGroups) == 0 &&
		e.HasAttachment == nil &&
		e.After == nil &&
		e.Before == nil &&
		e.LargerThan == nil &&
		e.SmallerThan == nil &&
		len(e.SubjectSubstrings) == 0 &&
		len(e.FilenameSubstrings) == 0 &&
		len(e.ListIDSubstrings) == 0 &&
		len(e.AccountAddrs) == 0 &&
		len(e.ReceivedAddrs) == 0 &&
		len(e.ConversationIDs) == 0 &&
		len(e.MessageTypes) == 0
}

// IsEmpty reports whether the filter has no restrictions. A zero-value
// Filter is empty and backends should skip filter resolution entirely.
func (f Filter) IsEmpty() bool {
	return len(f.ConversationScope) == 0 && len(f.AccountScopes) == 0 && len(f.MessageIDs) == 0 &&
		len(f.SourceIDs) == 0 &&
		len(f.ConversationIDs) == 0 &&
		len(f.SenderTerms) == 0 &&
		f.SenderDomain == "" &&
		len(f.SenderGroups) == 0 &&
		len(f.SenderExactGroups) == 0 &&
		len(f.RecipientAnyGroups) == 0 &&
		len(f.ToGroups) == 0 &&
		len(f.CcGroups) == 0 &&
		len(f.BccGroups) == 0 &&
		len(f.LabelGroups) == 0 &&
		f.HasAttachment == nil &&
		f.After == nil && f.TimedAfter == nil &&
		f.Before == nil && f.TimedBefore == nil &&
		f.LargerThan == nil &&
		f.SmallerThan == nil &&
		len(f.SubjectSubstrings) == 0 &&
		len(f.FilenameSubstrings) == 0 &&
		len(f.ListIDSubstrings) == 0 &&
		len(f.ListIDExactGroups) == 0 &&
		f.ListID == "" &&
		len(f.MessageTypes) == 0 &&
		f.Exclude.IsEmpty()
}

const MaxFilterMessageIDs = 2_000

var ErrFilterTooLarge = errors.New("vector message ID filter exceeds 2000 IDs")

func ValidateFilter(filter Filter) error {
	if err := search.ValidateAccountScopes(filter.AccountScopes); err != nil {
		return err
	}
	if len(filter.MessageIDs) > MaxFilterMessageIDs {
		return ErrFilterTooLarge
	}
	return nil
}

// Hit is one search result.
type Hit struct {
	MessageID int64
	Score     float64 // backend-native score
	Rank      int     // 1-based rank within this signal
}

// ChunkHit scores one embedded chunk against a query vector.
// ChunkCharStart/ChunkCharEnd are rune offsets into the source text identified
// by SourceBasis, matching embeddings.chunk_char_*.
type ChunkHit struct {
	ChunkIndex     int
	ChunkCharStart int
	ChunkCharEnd   int
	SourceBasis    SourceBasis
	Score          float64 // backend-native; higher is better (1 - distance)
}

// ChunkScoringBackend scores every embedded chunk of a message against a
// query vector. sqlitevec and pgvector backends implement this.
type ChunkScoringBackend interface {
	Backend
	ScoreMessageChunks(ctx context.Context, gen GenerationID, messageID int64, queryVec []float32) ([]ChunkHit, error)
}

// PersonBackend is the separate person-owned vector capability. Person IDs
// never enter the message-owned Backend methods or result types.
type PersonBackend interface {
	PersonCoverageCounter
	UpsertPersons(ctx context.Context, gen GenerationID, persons []PersonEmbedding) error
	ListPersonRevisions(ctx context.Context, gen GenerationID) (map[int64]string, error)
	DeletePersonsNotIn(ctx context.Context, gen GenerationID, currentPersonIDs []int64) error
	SearchPeople(ctx context.Context, gen GenerationID, queryVec []float32, k int, personIDs []int64) ([]PersonHit, error)
}

// PersonCoverageCounter reports terminal person publications that have no
// searchable vector for a generation.
type PersonCoverageCounter interface {
	CountRejectedPersons(ctx context.Context, gen GenerationID) (int64, error)
}

// Stats reports the size of one generation (or 0 for totals).
type Stats struct {
	EmbeddingCount int64
	// PendingCount, under the scan-and-fill design, is the number of live
	// messages still needing embedding for this generation (embed_gen <>
	// gen), computed from the main DB rather than a queue table. It is 0
	// for the aggregate (gen == 0) path. The name is retained for API
	// stability; semantically it is now a "missing" count.
	PendingCount int64
	StorageBytes int64
}

// BuildScopeBackend can pin coverage gates to a new scope over shared storage.
// The original backend retains ownership of the shared storage handle.
type BuildScopeBackend interface {
	Backend
	WithBuildScope(scope BuildScope) Backend
}

// Backend is the minimum contract a vector store must implement.
type Backend interface {
	EmbeddingCheckpoints() EmbeddingCheckpoints

	// CreateGeneration starts (or resumes) a building generation.
	// fingerprint is stored verbatim on the row; pass
	// Config.GenerationFingerprint() so a later config change (model,
	// dimension, or any preprocess toggle) trips
	// ResolveActiveForFingerprint and forces a --full-rebuild instead
	// of silently mixing inconsistently-prepared vectors.
	CreateGeneration(ctx context.Context, model string, dimension int, fingerprint string) (GenerationID, error)

	// ActivateGeneration atomically retires the current active generation
	// (if any, deleting its embeddings on backends that share an index
	// graph) and promotes gen to active. The promotion enforces that gen is
	// in state='building' and — unless force is true — that gen has full
	// coverage (no live message still needs embedding for it, i.e.
	// missing==0). On PG the coverage gate is folded into the same
	// transaction as the state flip; on SQLite (cross-DB) it is a Go
	// pre-check before the flip, with the full-scan backstop covering the
	// TOCTOU window. force bypasses the coverage gate (operator `--force`).
	// On a gate failure the backend returns a precise error distinguishing
	// missing-coverage vs not-building.
	ActivateGeneration(ctx context.Context, gen GenerationID, force bool) error

	// RetireGeneration marks gen as retired (a state flip on its
	// index_generations row), and on backends that share an index graph
	// (pgvector) also deletes the generation's embeddings so the shared HNSW
	// graph stays generation-clean. (There is no pending queue to reap under
	// scan-and-fill.) Unless force is true, the state-flip UPDATE refuses to
	// retire a generation in state='active', returning ErrRefuseRetireActive
	// WITHOUT deleting anything; the guard is enforced atomically inside the
	// retire transaction so a concurrent activation between a caller's
	// pre-flight read and the flip cannot retire (and on pgvector delete the
	// embeddings of) the now-serving generation. force bypasses the guard
	// (operator `--force-active`) and retires unconditionally.
	RetireGeneration(ctx context.Context, gen GenerationID, force bool) error

	// ActiveGeneration returns the current active generation, or
	// ErrNoActiveGeneration if none exists.
	ActiveGeneration(ctx context.Context) (Generation, error)
	BuildingGeneration(ctx context.Context) (*Generation, error)

	Upsert(ctx context.Context, gen GenerationID, chunks []Chunk) error
	Search(ctx context.Context, gen GenerationID, queryVec []float32, k int, filter Filter) ([]Hit, error)
	Delete(ctx context.Context, gen GenerationID, messageIDs []int64) error
	Stats(ctx context.Context, gen GenerationID) (Stats, error)

	// EmbeddedMessageCount reports how many distinct in-scope LIVE, stamped
	// (embed_gen == gen) messages actually have at least one embedding row
	// for gen. This is the "embedded" leg of the coverage readout (live /
	// embedded / blank / missing). It lives on the backend because the
	// embeddings table is in vectors.db on SQLite (and the main DB on PG);
	// only the backend holds that handle. The live+stamped+scope intersection
	// is REQUIRED for the coverage invariant to hold: SQLite intersects the
	// vectors.db embedding ids against an in-scope live+stamped query on the
	// main DB (cross-DB json_each, mirroring dropDeletedFromSource), while
	// PostgreSQL uses a single JOIN to messages. Distinct from
	// Stats.EmbeddingCount only in intent: this is the dedicated coverage
	// helper and never folds the aggregate (gen == 0) path.
	EmbeddedMessageCount(ctx context.Context, gen GenerationID) (int64, error)

	// LoadVector returns the embedding for a specific message in the
	// active generation. Returns ErrNoActiveGeneration if none exists, or
	// a descriptive error if the message isn't embedded in the active
	// generation.
	LoadVector(ctx context.Context, messageID int64) ([]float32, error)

	// ResetWatermarkBelow lowers the scan-and-fill forward-scan watermark
	// for EVERY generation to at most minID-1 (clamped at 0), so the next
	// incremental RunOnce re-scans from below minID and re-finds rows whose
	// embed_gen was just reset to NULL (repair-encoding). Without it, a
	// repaired message whose id sits BELOW the current watermark would never
	// be re-found by an incremental scan (the scan applies `id > watermark`)
	// and would only be recovered by a full-scan backstop. Lowering is a MIN
	// against the stored watermark, so it never pushes the cursor FORWARD past
	// unswept work; a row already at/below the watermark is left untouched.
	// minID < 1 is a no-op. The watermark lives in vectors.db on SQLite and
	// the main DB on PostgreSQL, so each backend implements it against its
	// own handle/dialect. Idempotent.
	ResetWatermarkBelow(ctx context.Context, minID int64) error

	Close() error
}

// SearchMetadata reports bounded-search behavior that cannot be inferred from
// result length. Exact backends may omit this optional capability.
type SearchMetadata struct {
	// CandidatePoolOmitted reports an eligible identity outside the retained
	// union after a retrieval method actually exceeded KPerSignal.
	CandidatePoolOmitted bool
	PoolSaturated        bool
	// Accelerator identifies the SQLite retrieval path: vec1_ivf_opq,
	// exact-filter, exact, or exact-fallback. Other backends leave it empty.
	Accelerator string
}

// MetadataSearchingBackend is an optional search capability for backends with
// explicit candidate work ceilings.
type MetadataSearchingBackend interface {
	SearchWithMetadata(
		ctx context.Context,
		gen GenerationID,
		queryVec []float32,
		k int,
		filter Filter,
	) ([]Hit, SearchMetadata, error)
}

// FilteredCoverageBackend is the optional exact-coverage capability used by
// callers that resolve a canonical message-ID population in another database.
// The vector backend intersects that population with one generation.
type FilteredCoverageBackend interface {
	EmbeddedMessageCountForIDs(ctx context.Context, gen GenerationID, messageIDs []int64) (int64, error)
}

// CoverageSnapshotBackend intersects a generation with live, stamped messages
// captured from one main-database read snapshot, each mapped to the embedding
// revision that snapshot read. Implementations count only vectors for the
// supplied population at those revisions and do not re-read mutable message
// lifecycle state. Callers page at FilteredCoverageBatchSize.
type CoverageSnapshotBackend interface {
	EmbeddedMessageCountForSnapshot(ctx context.Context, gen GenerationID, stampedRevisions map[int64]int64) (int64, error)
}

// EmbeddingCoverage partitions the in-scope live messages for one generation:
// Stamped messages carry the generation's embed_gen, and Embedded counts the
// stamped messages that also have at least one vector.
type EmbeddingCoverage struct {
	Live     int64
	Stamped  int64
	Embedded int64
}

// CoverageCountingBackend is implemented by backends whose vectors share the
// main database. It reads every coverage count from one statement, so the
// counts describe one snapshot without moving message IDs to the client.
type CoverageCountingBackend interface {
	EmbeddingCoverage(ctx context.Context, gen GenerationID, scope BuildScope) (EmbeddingCoverage, error)
}

// OrphanEmbeddingPruner removes message embeddings whose authoritative
// message row no longer exists. Soft-deleted messages still exist and are
// deliberately retained. The return value counts distinct
// (generation, message) pairs, not chunks.
type OrphanEmbeddingPruner interface {
	PruneOrphanEmbeddings(ctx context.Context) (int64, error)
}

// IneligibleEmbeddingPruner reconciles message/context vectors against current
// archive policy across every generation. Counts are generation/message pairs.
// Call without holding a policy fence; the backend owns each bounded batch.
type IneligibleEmbeddingPruner interface {
	PruneIneligibleEmbeddings(ctx context.Context) (int64, error)
}

// FilteredCoverageBatchSize is the maximum number of canonical message IDs a
// filtered coverage backend accepts per call. Coverage callers page at this
// boundary so neither SQL bind arrays nor cross-database JSON blobs grow with
// archive size.
const FilteredCoverageBatchSize = 256

// FusingBackend is an optional capability implemented by backends that
// can fuse FTS + vector results. The hybrid engine checks
// for this via type assertion.
//
// FusedSearch returns the RRF-ordered hits, search metadata, and
// any error. PoolSaturated is true when either the BM25 or the ANN
// per-signal pool produced MORE THAN KPerSignal candidates — each pool
// is over-fetched by one probe row (cap KPerSignal+1) and that probe
// slot filled, so the final result set may have truncated
// potentially-relevant hits. (The over-fetch/probe is the implementation's
// chosen way to detect the cap; both concrete backends use it.) Bounded
// ANN search also sets it when its work ceiling leaves the pool underfilled.
// Callers surface this to clients as pool_saturated so the user can raise
// KPerSignal or narrow the query.
type FusingBackend interface {
	Backend
	FusedSearch(ctx context.Context, req FusedRequest) (hits []FusedHit, metadata SearchMetadata, err error)
}

// FusedRequest is the parameter bundle for a single-query fused hybrid search.
type FusedRequest struct {
	// FTSTerms are dialect-neutral, already-tokenized and
	// punctuation-filtered search terms. An empty/nil slice skips the
	// BM25 leg (vector-only). Each FusingBackend renders the terms via
	// its own query dialect's BuildFTSTerm (SQLite FTS5 MATCH;
	// PostgreSQL to_tsquery with :* prefix lexemes), so both backends
	// prefix-match the SAME term set rather than diverging on a
	// pre-built dialect-specific expression.
	FTSTerms     []string
	QueryVec     []float32 // query embedding; nil skips ANN
	Generation   GenerationID
	KPerSignal   int
	Limit        int
	RRFK         int
	SubjectBoost float64
	SubjectTerms []string // lowercased query terms used for subject-boost check
	Filter       Filter
}

// FusedHit is one result from a fused query. BM25Score/VectorScore are
// NaN when the message did not appear in that signal.
type FusedHit struct {
	MessageID      int64
	RRFScore       float64
	BM25Score      float64 // math.NaN() if missing
	VectorScore    float64 // math.NaN() if missing
	SubjectBoosted bool
}

// ScopePublicationMessageIDs includes preserved members as well as new chunks.
func ScopePublicationMessageIDs(scopes []DocumentScopePublication) []int64 {
	seen := make(map[int64]bool)
	var ids []int64
	add := func(id int64) {
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for _, scope := range scopes {
		for _, doc := range scope.Documents {
			for _, id := range doc.Members {
				add(id)
			}
		}
		for _, chunk := range scope.Chunks {
			add(chunk.MessageID)
		}
	}
	return ids
}

// IneligibleVisualPruner reconciles current and pending visual tokens in every
// generation, retaining current eligible publications and releasing W per batch.
type IneligibleVisualPruner interface {
	PruneIneligibleVisuals(ctx context.Context) (int64, error)
}
