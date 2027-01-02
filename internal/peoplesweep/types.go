package peoplesweep

import (
	"errors"
	"time"

	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/personscope"
)

// ChangeKind classifies why a tracked person's archive scope became dirty.
type ChangeKind string

// EvidenceChangeEffect is the closed lifecycle effect known by the mutation
// publisher while both sides of a source or identity change are available.
type EvidenceChangeEffect string

const (
	ChangeUpsert      ChangeKind = "upsert"
	ChangeDelete      ChangeKind = "delete"
	ChangeScope       ChangeKind = "scope"
	ChangeTracking    ChangeKind = "tracking"
	ChangePublication ChangeKind = "publication"

	EvidenceEffectNone               EvidenceChangeEffect = ""
	EvidenceEffectSourceDeleted      EvidenceChangeEffect = "source-deleted"
	EvidenceEffectSourceEdited       EvidenceChangeEffect = "source-edited"
	EvidenceEffectScopeUnlinked      EvidenceChangeEffect = "scope-unlinked"
	EvidenceEffectIdentityReassigned EvidenceChangeEffect = "identity-reassigned"
	EvidenceEffectSourceReimported   EvidenceChangeEffect = "source-reimported"
	EvidenceEffectScopeRelinked      EvidenceChangeEffect = "scope-relinked"
)

// ArchiveChange is one immutable person-linked archive mutation. It carries
// only durable coordinates and classifications; archive text never enters the
// journal.
type ArchiveChange struct {
	Sequence       int64
	PersonID       int64
	SourceLane     SourceClass
	Kind           ChangeKind
	EvidenceEffect EvidenceChangeEffect
	SourceID       int64
	MessageID      int64
	AttachmentID   int64
	OccurrenceKey  string
	RecordedAt     time.Time
}

// CursorKey identifies one independent source/program/catalog progress lane
// for a durable person.
type CursorKey struct {
	PersonID           int64       `json:"person_id"`
	SourceLane         SourceClass `json:"source_lane"`
	ProgramFingerprint string      `json:"program_fingerprint"`
	CatalogFingerprint string      `json:"catalog_fingerprint"`
}

// Cursor is the durable progress for one fingerprinted source lane.
type Cursor struct {
	Key                    CursorKey
	OptimisticSequence     int64
	ReconcileUpperKey      string
	ReconcileAfterKey      string
	ReconciliationComplete bool
	BackstopUpperKey       string
	BackstopAfterKey       string
	LastBackstopAt         *time.Time
}

// GenerationCursorMode identifies which independent cursor a generation
// mutation advances.
type GenerationCursorMode string

const (
	GenerationCursorOptimistic     GenerationCursorMode = "optimistic"
	GenerationCursorReconciliation GenerationCursorMode = "reconciliation"
	GenerationCursorBackstop       GenerationCursorMode = "backstop"
)

// GenerationCursor is the compare-and-set input for one leased sweep pass.
type GenerationCursor struct {
	Key              CursorKey            `json:"key"`
	Mode             GenerationCursorMode `json:"mode"`
	CursorFrom       int64                `json:"cursor_from"`
	CursorThrough    int64                `json:"cursor_through"`
	ReconcileFromKey string               `json:"reconcile_from_key"`
	ReconcileToKey   string               `json:"reconcile_to_key"`
	BackstopUpperKey string               `json:"backstop_upper_key"`
}

// GapRequest bounds one ascending tracked-person reconciliation pass.
type GapRequest struct {
	ProgramFingerprint string
	CatalogFingerprint string
	SourceLanes        []SourceClass
	AfterPersonID      int64
	PersonID           int64 // when positive, only this tracked person
	Limit              int
	Now                time.Time
	BackstopInterval   time.Duration
	ForceBackstop      bool
}

// GapResult reports the durable work produced by one bounded pass.
type GapResult struct {
	PeopleScanned int
	// PersonIDs is the bounded tracked-person page, including people without
	// extraction gaps, so other sweep work can use the same scan.
	PersonIDs    []int64
	WorkCreated  int
	NextPersonID int64
}

// ClaimRequest identifies a worker, lease duration, and optional run-local
// people that should not be reclaimed after a benign deferral.
// AvailableAt is retained for orchestration metadata; retry eligibility is
// always evaluated against the database clock.
type ClaimRequest struct {
	WorkerID         string
	LeaseDuration    time.Duration
	AvailableAt      time.Time
	PersonID         int64
	ExcludePersonIDs []int64
}

// Lease is the fenced ownership token required by sweep mutations.
type Lease struct {
	PersonID     int64
	WorkerID     string
	Fence        int64
	ExpiresAt    time.Time
	AttemptCount int
}

// WorkFailure records a retry decision without inference usage accounting.
type WorkFailure struct {
	Lease     Lease
	AttemptID string
	Class     FailureClass
	RetryAt   time.Time
}

// FailureClass is the closed reason a leased person sweep did not complete.
type FailureClass string

const (
	FailurePolicy        FailureClass = "policy"
	FailureBudget        FailureClass = "budget"
	FailureLeaseLost     FailureClass = "lease_lost"
	FailureRateLimited   FailureClass = "rate_limited"
	FailureTimeout       FailureClass = "timeout"
	FailureProviderHTTP  FailureClass = "provider_http"
	FailureInvalidOutput FailureClass = "invalid_output"
	FailureArchiveGap    FailureClass = "archive_gap"
	FailureInternal      FailureClass = "internal"
)

var ErrLeaseLost = errors.New("person sweep lease fence is no longer current")

type Usage struct {
	Requests              int
	InputTokens           int64
	OutputTokens          int64
	EstimatedCostMicroUSD int64
}

var (
	ErrBudgetExceeded = errors.New("person sweep budget exceeded")
	ErrBudgetOverflow = errors.New("person sweep budget calculation overflow")
)

type RunMode string

const (
	RunIncremental RunMode = "incremental"
	RunBackstop    RunMode = "backstop"
)

type RunKind string

const (
	RunScheduled RunKind = "scheduled"
	RunManual    RunKind = "manual"
)

type RunStatus string

const (
	RunRunning   RunStatus = "running"
	RunSucceeded RunStatus = "succeeded"
	RunPartial   RunStatus = "partial"
	RunFailed    RunStatus = "failed"
)

type AttemptStatus string

const (
	AttemptRunning   AttemptStatus = "running"
	AttemptSucceeded AttemptStatus = "succeeded"
	AttemptFailed    AttemptStatus = "failed"
	AttemptCancelled AttemptStatus = "cancelled"
)

type StartRun struct {
	ID                  string
	Kind                RunKind
	Mode                RunMode
	ProgramFingerprint  string
	CatalogFingerprint  string
	ProviderFingerprint string
	StartedAt           time.Time
}

type Run struct {
	StartRun

	Status      RunStatus
	CompletedAt *time.Time
}

type StartAttempt struct {
	Recheck        ApplyMutationMetadata
	ID             string
	RunID          string
	PersonID       int64
	LeaseFence     int64
	Mode           RunMode
	CursorEnvelope []GenerationCursor
	EnvelopeHash   string
	StartedAt      time.Time
}

// Provider call purposes. Extraction spends a primary call and at most one
// repair call on the same batch ordinal; the person brief spends a brief call
// and at most one brief_repair call on its own, later, batch ordinal.
const (
	ProviderCallPurposePrimary     = "primary"
	ProviderCallPurposeRepair      = "repair"
	ProviderCallPurposeBrief       = "brief"
	ProviderCallPurposeBriefRepair = "brief_repair"
)

type ProviderCallCoordinate struct {
	BatchOrdinal int    `json:"batch_ordinal"`
	CallOrdinal  int    `json:"call_ordinal"`
	Purpose      string `json:"purpose"`
}

type BudgetReservationRequest struct {
	RunID                 string
	AttemptID             string
	BatchOrdinal          int
	CallOrdinal           int
	Purpose               string
	PersonID              int64
	ProviderFingerprint   string
	UTCDate               string
	InputHash             string
	ItemCount             int
	EstimatedRequests     int
	EstimatedInputTokens  int64
	EstimatedOutputTokens int64
	EstimatedCostMicroUSD int64
	Budget                BudgetConfig
}

type BudgetReservation struct {
	ID       string
	Request  BudgetReservationRequest
	Released bool
}

type CompletedUsage struct {
	BatchOrdinal      int
	CallOrdinal       int
	Purpose           string
	ProviderRequestID string
	Usage             TokenUsage
	UsageKnown        bool
	Latency           time.Duration
}

type FailureFinalization struct {
	Lease        Lease
	AttemptID    string
	Class        FailureClass
	RetryAt      time.Time
	Reservations []BudgetReservation
	Completed    []CompletedUsage
	FinalizedAt  time.Time
}

type RunFilter struct {
	PersonID            int64
	ProviderFingerprint string
	Limit               int
}

type AttemptFilter struct {
	RunID               string
	PersonID            int64
	ProviderFingerprint string
	Limit               int
}

type RunSummary struct {
	ID                  string
	Kind                RunKind
	Mode                RunMode
	Status              RunStatus
	ProgramFingerprint  string
	CatalogFingerprint  string
	ProviderFingerprint string
	Attempts            int
	Successes           int
	Failures            int
	ProjectedWrites     int
	Usage               Usage
	StartedAt           time.Time
	CompletedAt         *time.Time
}

type AttemptSummary struct {
	StartedAt    time.Time
	CompletedAt  *time.Time
	ID           string
	RunID        string
	PersonID     int64
	Status       AttemptStatus
	FailureClass FailureClass
	// BriefFailureClass is why the attempt's person brief call produced no
	// version while the attempt itself succeeded. It is empty when the attempt
	// ran no brief call, or when the brief was stored.
	BriefFailureClass   FailureClass
	CursorEnvelope      []GenerationCursor
	EnvelopeHash        string
	ProgramFingerprint  string
	CatalogFingerprint  string
	ProviderFingerprint string
	GenerationID        *int64
	GenerationKey       string
	SeedCount           int
	ContextCount        int
	ClaimCount          int
	DecisionCount       int
	ProjectedWrites     int
	ProviderRequestID   string
	Usage               Usage
	Latency             time.Duration
}

// AttemptChanges separates an attempt's counters from observations linked to
// its generation. A replay can link to all the same decisions and write nothing.
type AttemptChanges struct {
	ID                string        `json:"id"`
	RunID             string        `json:"run_id"`
	PersonID          int64         `json:"person_id"`
	Status            AttemptStatus `json:"status"`
	FailureClass      FailureClass  `json:"failure_class,omitempty"`
	BriefFailureClass FailureClass  `json:"brief_failure_class,omitempty"`
	StartedAt         time.Time     `json:"started_at"`
	CompletedAt       *time.Time    `json:"completed_at"`
	Generation        struct {
		ID     *int64 `json:"id"`
		State  string `json:"state"`
		Reason string `json:"reason,omitempty"`
	} `json:"generation"`
	ProjectedWriteCount  int                     `json:"projected_write_count"`
	Targets              []AttemptTarget         `json:"targets"`
	EvidenceStatusEvents []AttemptEvidenceStatus `json:"evidence_status_events"`
	Briefs               []AttemptBrief          `json:"briefs"`
}

type AttemptTarget struct {
	personfacts.TargetRef `json:",inline"`

	Name            string            `json:"-"` // field name for text output
	OtherAttemptIDs []string          `json:"other_attempt_ids,omitempty"`
	Decisions       []AttemptDecision `json:"decisions"`
}

type AttemptDecision struct {
	ClaimKey string `json:"claim_key"`
	// Keep the submitted text verbatim, even for invalid JSON rejected by the resolver.
	Value             string                       `json:"value"`
	NormalizedValue   string                       `json:"normalized_value,omitempty"`
	Action            personfacts.DecisionAction   `json:"action"`
	Reason            personfacts.DecisionReason   `json:"reason"`
	Outcome           *personfacts.DecisionOutcome `json:"outcome"`
	CompetingClaimKey string                       `json:"competing_claim_key,omitempty"`
	Projection        *AttemptProjection           `json:"projection,omitzero"`
	Replaced          string                       `json:"replaced,omitempty"`
	ReplacedReason    string                       `json:"replaced_reason,omitempty"`
	Evidence          []AttemptEvidence            `json:"evidence,omitempty"`
}

type AttemptProjection struct {
	personfacts.ProjectionRef `json:",inline"`

	State                 string `json:"state"`
	SupersededByAttemptID string `json:"superseded_by_attempt_id,omitempty"`
	SuccessorValue        string `json:"successor_value,omitempty"`
}

type AttemptEvidence struct {
	Key            string    `json:"key"`
	EventTime      time.Time `json:"event_time"`
	Excerpt        string    `json:"excerpt,omitempty"`
	ExcerptRemoved bool      `json:"excerpt_removed,omitzero"`
	Supported      bool      `json:"supported"`
}

type AttemptEvidenceStatus struct {
	OtherAttemptIDs []string                         `json:"other_attempt_ids,omitempty"`
	EvidenceKey     string                           `json:"evidence_key"`
	SourceVersion   string                           `json:"source_version"`
	Supported       bool                             `json:"supported"`
	Reason          personfacts.EvidenceStatusReason `json:"reason"`
}

type AttemptBrief struct {
	Version     int       `json:"version"`
	Status      string    `json:"status"`
	GeneratedAt time.Time `json:"generated_at"`
}

// OperationalStatus is the safe, aggregate state exposed to operators. It
// intentionally excludes evidence, request bodies, credentials, and retry
// headers.
type OperationalStatus struct {
	DirtyCount       int
	LeasedCount      int
	RetryCount       int
	OldestDirtyAt    *time.Time
	JournalHighWater int64
	CursorHighWater  int64
	LastFailure      FailureClass
}

// EvidenceRef is a durable, versioned coordinate into an archive source.
type EvidenceRef struct {
	SourceLane      SourceClass `json:"source_lane"`
	SourceID        int64       `json:"source_id"`
	MessageID       int64       `json:"message_id"`
	AttachmentID    int64       `json:"attachment_id"`
	SourceMessageID string      `json:"source_message_id"`
	OccurrenceKey   string      `json:"occurrence_key"`
	ChunkKey        string      `json:"chunk_key"`
	SpanStart       int         `json:"span_start"`
	SpanEnd         int         `json:"span_end"`
}

type TextSpan struct {
	Start int
	End   int
}

type EvidenceItem struct {
	Ref                 EvidenceRef
	EvidenceKey         string
	PersonID            int64
	SubjectPersonID     *int64
	SourceClass         SourceClass
	SourceVersion       string
	ContentSHA256       string
	EventTime           time.Time
	RecordedTime        time.Time
	Excerpt             string
	Highlight           TextSpan
	Provenance          personscope.Provenance
	IdentityBasisPoints int
	Directness          personfacts.EvidenceDirectness
	Authority           personfacts.EvidenceAuthority
	Tombstone           bool
}

type WindowRequest struct {
	PersonID        int64
	Lane            SourceClass
	Mode            GenerationCursorMode
	AfterSequence   int64
	ThroughSequence int64
	ReconcileAfter  string
	ReconcileUpper  string
	BackstopUpper   string
	Limit           int
}

type PersonWindow struct {
	Changes            []ArchiveChange
	Seeds              []EvidenceItem
	NextSequence       int64
	NextReconcileKey   string
	CapturedUpperKey   string
	ReconciliationDone bool
}

type ContextRequest struct {
	PersonID                 int64
	Target                   personfacts.TargetDescriptor
	CandidateMessageIDs      []int64
	SourceClasses            []SourceClass
	SourceSince              string
	SourceUntil              string
	HistoricalCandidateLimit int
	Limit                    int
	// ThroughSequence, when positive, excludes messages the person's change
	// journal first recorded after that sequence, so a caller that records the
	// sequence as its boundary never sees archive state the boundary omits.
	// Messages with no journal row for the person are always admitted.
	ThroughSequence int64
}

type MultiTargetContextRequest struct {
	PersonID                 int64
	Targets                  []personfacts.TargetDescriptor
	CandidateMessageIDs      []int64
	SourceClasses            []SourceClass
	SourceSince              string
	SourceUntil              string
	HistoricalCandidateLimit int
	Limit                    int
	ThroughSequence          int64
}

type HistoricalCandidateRequest struct {
	PersonID      int64
	SourceClasses []SourceClass
	SourceSince   string
	SourceUntil   string
	Limit         int
	// ThroughSequence bounds the listing by journal position exactly as
	// ContextRequest.ThroughSequence does.
	ThroughSequence int64
	// AuthoredByPerson keeps the owner's side out of the candidate limit.
	// Pinned email sources are candidates only. Hydration still has to
	// authenticate each message before the person can be its subject.
	AuthoredByPerson bool
}

var ErrSourceTextUnavailable = errors.New("person sweep source has no durable text")

// ErrPersonSweepMessageUnavailable reports that a requested message cannot be
// hydrated as evidence for the person: it is deleted, outside the person's
// scope, carries no durable text, or the person's journal first recorded it
// after the requested sequence. It is the one hydration failure a caller may
// treat as "the message is missing"; every other error is operational and
// must propagate.
var ErrPersonSweepMessageUnavailable = errors.New(
	"person sweep message is unavailable: deleted, out of scope, without durable text, or past the sequence")
