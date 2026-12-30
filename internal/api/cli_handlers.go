package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/pflag"
	"go.kenn.io/msgvault/internal/accountops"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/cacheops"
	"go.kenn.io/msgvault/internal/cligrammar"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/collectionops"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/deletion"
	msgexport "go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/githubsync"
	"go.kenn.io/msgvault/internal/identityops"
	imapclient "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/mailrecords"
	"go.kenn.io/msgvault/internal/opserr"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/provideridentity"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/senderauth"
	"go.kenn.io/msgvault/internal/senderclass"
	"go.kenn.io/msgvault/internal/sourceops"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/visibility"
)

// CLIStore exposes archive operations needed by CLI-compatible HTTP routes.
// These routes preserve local CLI output contracts while keeping SQLite access
// inside the daemon process.
type CLIStore interface {
	GetStatsForScope(sourceIDs []int64) (*store.Stats, error)
	GetSourcesByIdentifierOrDisplayName(query string) ([]*store.Source, error)
	GetSourcesByTypeAndAccount(sourceType, accountEmail string) ([]*store.Source, error)
	GetCollectionByName(name string) (*store.CollectionWithSources, error)
	GetCollectionSourceIDs(name string) ([]int64, error)
	ListCollections() ([]*store.CollectionWithSources, error)
	CreateCollection(name, description string, sourceIDs []int64) (*store.Collection, error)
	AddSourcesToCollection(name string, sourceIDs []int64) error
	RemoveSourcesFromCollection(name string, sourceIDs []int64) error
	RenameCollectionContext(ctx context.Context, name, newName string) error
	DeleteCollection(name string) error
	UpdateSourceDisplayName(sourceID int64, displayName string) error
	ListSources(sourceType string) ([]*store.Source, error)
	GetSourceByID(id int64) (*store.Source, error)
	ListAccountIdentities(sourceID int64) ([]store.AccountIdentity, error)
	AddAccountIdentity(sourceID int64, address, signal string) error
	RemoveAccountIdentity(sourceID int64, address string) (int64, error)
	SourceMessageCountsContext(ctx context.Context) (map[int64]store.SourceMessageCounts, error)
	NeedsFTSBackfill() bool
	NeedsFTSBackfillQuick() bool
	BackfillFTS(progress func(done, total int64)) (int64, error)
	RebuildFTS(progress func(done, total int64)) (int64, error)
}

// ctxCLIStatsStore is an optional extension of CLIStore for stores that can
// cancel scoped statistics queries with the request. Older CLIStore
// implementations retain the context-free compatibility path.
type ctxCLIStatsStore interface {
	GetStatsForScopeContext(ctx context.Context, sourceIDs []int64) (*store.Stats, error)
}

// ContextCLIStore is the production request-aware extension for CLIStore
// database reads and maintenance work. bindCLIStoreContext keeps the legacy
// CLIStore surface available to in-process compatibility implementations while
// statically checked production adapters implement this complete extension.
type ContextCLIStore interface {
	GetStatsForScopeContext(ctx context.Context, sourceIDs []int64) (*store.Stats, error)
	GetSourcesByIdentifierOrDisplayNameContext(ctx context.Context, query string) ([]*store.Source, error)
	GetSourcesByTypeAndAccountContext(ctx context.Context, sourceType, accountEmail string) ([]*store.Source, error)
	GetCollectionByNameContext(ctx context.Context, name string) (*store.CollectionWithSources, error)
	GetCollectionSourceIDsContext(ctx context.Context, name string) ([]int64, error)
	ListCollectionsContext(ctx context.Context) ([]*store.CollectionWithSources, error)
	CreateCollectionContext(
		ctx context.Context,
		name, description string,
		sourceIDs []int64,
	) (*store.Collection, error)
	AddSourcesToCollectionContext(ctx context.Context, name string, sourceIDs []int64) error
	RemoveSourcesFromCollectionContext(ctx context.Context, name string, sourceIDs []int64) error
	DeleteCollectionContext(ctx context.Context, name string) error
	UpdateSourceDisplayNameContext(ctx context.Context, sourceID int64, displayName string) error
	ListSourcesContext(ctx context.Context, sourceType string) ([]*store.Source, error)
	GetSourceByIDContext(ctx context.Context, id int64) (*store.Source, error)
	ListAccountIdentitiesContext(ctx context.Context, sourceID int64) ([]store.AccountIdentity, error)
	AddAccountIdentityContext(ctx context.Context, sourceID int64, address, signal string) error
	RemoveAccountIdentityContext(ctx context.Context, sourceID int64, address string) (int64, error)
	CountIdentityDiscoveryMessagesContext(ctx context.Context, sourceID int64) (int64, error)
	ScanIdentityDiscoveryPageContext(
		ctx context.Context,
		sourceID, afterID int64,
		limit int,
	) (store.IdentityDiscoveryPage, error)
	ScanIdentityObservationsForSourceMessageIDsContext(
		ctx context.Context,
		sourceID int64,
		sourceMessageIDs []string,
	) ([]store.IdentityObservation, error)
	AddAccountIdentitiesBatchContext(
		ctx context.Context,
		sourceID int64,
		candidates []store.IdentityConfirmation,
	) ([]store.IdentityConfirmationOutcome, error)
	MergeConfirmedAccountIdentitySignalsContext(
		ctx context.Context,
		sourceID int64,
		candidates []store.IdentityConfirmation,
	) ([]store.IdentityConfirmationOutcome, error)
	NeedsFTSBackfillQuickContext(ctx context.Context) bool
	NeedsFTSBackfillContext(ctx context.Context) (bool, error)
	BackfillFTSContext(ctx context.Context, progress func(done, total int64)) (int64, error)
	RebuildFTSContext(ctx context.Context, progress func(done, total int64)) (int64, error)
}

type requestCLIStore struct {
	CLIStore

	contextStore ContextCLIStore
	ctx          context.Context
}

func bindCLIStoreContext(ctx context.Context, st CLIStore) CLIStore {
	contextStore, ok := st.(ContextCLIStore)
	if !ok {
		// Intentional compatibility fallback for in-process stores that
		// predate ContextCLIStore. The daemon production adapter has a static
		// interface assertion and production-path cancellation coverage.
		return st
	}
	return &requestCLIStore{CLIStore: st, contextStore: contextStore, ctx: ctx}
}

func (s *requestCLIStore) GetStatsForScope(sourceIDs []int64) (*store.Stats, error) {
	return s.contextStore.GetStatsForScopeContext(s.ctx, sourceIDs)
}

func (s *requestCLIStore) GetStatsForScopeContext(
	ctx context.Context,
	sourceIDs []int64,
) (*store.Stats, error) {
	return s.contextStore.GetStatsForScopeContext(ctx, sourceIDs)
}

func (s *requestCLIStore) GetSourcesByIdentifierOrDisplayName(query string) ([]*store.Source, error) {
	return s.contextStore.GetSourcesByIdentifierOrDisplayNameContext(s.ctx, query)
}

func (s *requestCLIStore) GetSourcesByTypeAndAccount(
	sourceType, accountEmail string,
) ([]*store.Source, error) {
	return s.contextStore.GetSourcesByTypeAndAccountContext(s.ctx, sourceType, accountEmail)
}

func (s *requestCLIStore) GetCollectionByName(name string) (*store.CollectionWithSources, error) {
	return s.contextStore.GetCollectionByNameContext(s.ctx, name)
}

func (s *requestCLIStore) GetCollectionSourceIDs(name string) ([]int64, error) {
	return s.contextStore.GetCollectionSourceIDsContext(s.ctx, name)
}

func (s *requestCLIStore) ListCollections() ([]*store.CollectionWithSources, error) {
	return s.contextStore.ListCollectionsContext(s.ctx)
}

func (s *requestCLIStore) CreateCollection(
	name, description string,
	sourceIDs []int64,
) (*store.Collection, error) {
	return s.contextStore.CreateCollectionContext(s.ctx, name, description, sourceIDs)
}

func (s *requestCLIStore) AddSourcesToCollection(name string, sourceIDs []int64) error {
	return s.contextStore.AddSourcesToCollectionContext(s.ctx, name, sourceIDs)
}

func (s *requestCLIStore) RemoveSourcesFromCollection(name string, sourceIDs []int64) error {
	return s.contextStore.RemoveSourcesFromCollectionContext(s.ctx, name, sourceIDs)
}

func (s *requestCLIStore) DeleteCollection(name string) error {
	return s.contextStore.DeleteCollectionContext(s.ctx, name)
}

func (s *requestCLIStore) UpdateSourceDisplayName(sourceID int64, displayName string) error {
	return s.contextStore.UpdateSourceDisplayNameContext(s.ctx, sourceID, displayName)
}

func (s *requestCLIStore) ListSources(sourceType string) ([]*store.Source, error) {
	return s.contextStore.ListSourcesContext(s.ctx, sourceType)
}

func (s *requestCLIStore) GetSourceByID(id int64) (*store.Source, error) {
	return s.contextStore.GetSourceByIDContext(s.ctx, id)
}

func (s *requestCLIStore) ListAccountIdentities(sourceID int64) ([]store.AccountIdentity, error) {
	return s.contextStore.ListAccountIdentitiesContext(s.ctx, sourceID)
}

func (s *requestCLIStore) AddAccountIdentity(sourceID int64, address, signal string) error {
	return s.contextStore.AddAccountIdentityContext(s.ctx, sourceID, address, signal)
}

func (s *requestCLIStore) RemoveAccountIdentity(sourceID int64, address string) (int64, error) {
	return s.contextStore.RemoveAccountIdentityContext(s.ctx, sourceID, address)
}

func (s *requestCLIStore) CountIdentityDiscoveryMessagesContext(
	_ context.Context,
	sourceID int64,
) (int64, error) {
	return s.contextStore.CountIdentityDiscoveryMessagesContext(s.ctx, sourceID)
}

func (s *requestCLIStore) ScanIdentityDiscoveryPageContext(
	_ context.Context,
	sourceID, afterID int64,
	limit int,
) (store.IdentityDiscoveryPage, error) {
	return s.contextStore.ScanIdentityDiscoveryPageContext(s.ctx, sourceID, afterID, limit)
}

func (s *requestCLIStore) ScanIdentityObservationsForSourceMessageIDsContext(
	_ context.Context,
	sourceID int64,
	sourceMessageIDs []string,
) ([]store.IdentityObservation, error) {
	return s.contextStore.ScanIdentityObservationsForSourceMessageIDsContext(
		s.ctx,
		sourceID,
		sourceMessageIDs,
	)
}

func (s *requestCLIStore) AddAccountIdentitiesBatchContext(
	_ context.Context,
	sourceID int64,
	candidates []store.IdentityConfirmation,
) ([]store.IdentityConfirmationOutcome, error) {
	return s.contextStore.AddAccountIdentitiesBatchContext(s.ctx, sourceID, candidates)
}

func (s *requestCLIStore) MergeConfirmedAccountIdentitySignalsContext(
	_ context.Context,
	sourceID int64,
	candidates []store.IdentityConfirmation,
) ([]store.IdentityConfirmationOutcome, error) {
	return s.contextStore.MergeConfirmedAccountIdentitySignalsContext(s.ctx, sourceID, candidates)
}

func (s *requestCLIStore) NeedsFTSBackfillQuick() bool {
	return s.contextStore.NeedsFTSBackfillQuickContext(s.ctx)
}

func (s *requestCLIStore) BackfillFTS(progress func(done, total int64)) (int64, error) {
	return s.contextStore.BackfillFTSContext(s.ctx, progress)
}

func (s *requestCLIStore) RebuildFTS(
	progress func(done, total int64),
) (int64, error) {
	return s.contextStore.RebuildFTSContext(s.ctx, progress)
}

func getCLIStatsForScope(
	ctx context.Context,
	st CLIStore,
	sourceIDs []int64,
) (*store.Stats, error) {
	if ctxStore, ok := st.(ctxCLIStatsStore); ok {
		return ctxStore.GetStatsForScopeContext(ctx, sourceIDs)
	}
	return st.GetStatsForScope(sourceIDs)
}

// CLIStartupMigrationStore exposes one-time startup migrations needed by
// setup-style CLI commands while keeping writes inside the daemon process.
type CLIStartupMigrationStore interface {
	RunStartupMigrationsContext(
		ctx context.Context,
		legacyIdentityAddresses []string,
	) (store.StartupMigrationResult, error)
}

// CLICacheBuilder runs the user-facing analytics cache build while streaming
// CLI output back to the HTTP caller.
type CLICacheBuilder interface {
	BuildCLICache(ctx context.Context, fullRebuild bool, emit func(CLICacheBuildEvent) error) error
}

type CLISyncRunner interface {
	RunCLISync(ctx context.Context, req CLISyncRequest, emit func(CLISyncEvent) error) error
}

type CLIVerifyRunner interface {
	RunCLIVerify(ctx context.Context, req CLIVerifyRequest, emit func(CLIVerifyEvent) error) error
}

type CLIRepairMessageRunner interface {
	RunCLIRepairMessage(ctx context.Context, req CLIRepairMessageRequest, emit func(CLIRepairMessageEvent) error) error
}

type CLIRunner interface {
	RunCLICommand(ctx context.Context, req CLIRunRequest, emit func(CLIRunEvent) error) error
}

type CLIAddCalendarPlanner interface {
	PlanCLIAddCalendar(ctx context.Context, req CLIAddCalendarPlanRequest) (CLIAddCalendarPlanResponse, error)
}

type CLIEmbeddingsPlanner interface {
	PlanCLIEmbeddings(ctx context.Context, req CLIEmbeddingsPlanRequest) (CLIEmbeddingsPlanResponse, error)
}

type CLIDeleteStagedPlanner interface {
	PlanCLIDeleteStaged(ctx context.Context, req CLIDeleteStagedPlanRequest) (CLIDeleteStagedPlanResponse, error)
}

type CLIDeletionManifestSaver interface {
	SaveCLIDeletionManifest(ctx context.Context, manifest *deletion.Manifest) error
}

type CLIDeduplicatePlanner interface {
	PlanCLIDeduplicate(ctx context.Context, req CLIDeduplicatePlanRequest) (CLIDeduplicatePlanResponse, error)
}

const (
	cliStreamEventTypeComplete = "complete"
	cliStreamEventTypeError    = "error"
)

type CLIRepairEncodingRunner interface {
	RunCLIRepairEncoding(ctx context.Context, emit func(CLIRepairEncodingEvent) error) error
}

// CLIDedupDeleteStore exposes the destructive dedup-delete operations used by
// the CLI-compatible HTTP routes.
type CLIDedupDeleteStore interface {
	CountAllDeduped() (int64, int64, error)
	CountDedupedBatches(batchIDs []string) ([]store.DedupedBatchCount, int64, error)
	DeleteAllDeduped() (int64, int64, error)
	DeleteDedupedBatch(batchID string) (int64, error)
	DeleteDedupedBatches(batchIDs []string) (int64, error)
	BackupDatabase(dst string) error
}

// ContextCLIDedupDeleteStore is the production request-aware extension for
// destructive dedup-delete planning, backup, and execution.
type ContextCLIDedupDeleteStore interface {
	CountAllDedupedContext(ctx context.Context) (int64, int64, error)
	CountDedupedBatchesContext(
		ctx context.Context,
		batchIDs []string,
	) ([]store.DedupedBatchCount, int64, error)
	DeleteAllDedupedContext(ctx context.Context) (int64, int64, error)
	DeleteDedupedBatchContext(ctx context.Context, batchID string) (int64, error)
	DeleteDedupedBatchesContext(ctx context.Context, batchIDs []string) (int64, error)
	BackupDatabaseContext(ctx context.Context, dst string) error
}

type requestCLIDedupDeleteStore struct {
	CLIDedupDeleteStore

	contextStore ContextCLIDedupDeleteStore
	ctx          context.Context
}

func bindCLIDedupDeleteStoreContext(
	ctx context.Context,
	st CLIDedupDeleteStore,
) CLIDedupDeleteStore {
	contextStore, ok := st.(ContextCLIDedupDeleteStore)
	if !ok {
		// Compatibility fallback for in-process stores. The production daemon
		// adapter is statically checked against the context extension.
		return st
	}
	return &requestCLIDedupDeleteStore{
		CLIDedupDeleteStore: st,
		contextStore:        contextStore,
		ctx:                 ctx,
	}
}

func (s *requestCLIDedupDeleteStore) CountAllDeduped() (int64, int64, error) {
	return s.contextStore.CountAllDedupedContext(s.ctx)
}

func (s *requestCLIDedupDeleteStore) CountDedupedBatches(
	batchIDs []string,
) ([]store.DedupedBatchCount, int64, error) {
	return s.contextStore.CountDedupedBatchesContext(s.ctx, batchIDs)
}

func (s *requestCLIDedupDeleteStore) DeleteAllDeduped() (int64, int64, error) {
	return s.contextStore.DeleteAllDedupedContext(s.ctx)
}

func (s *requestCLIDedupDeleteStore) DeleteDedupedBatch(batchID string) (int64, error) {
	return s.contextStore.DeleteDedupedBatchContext(s.ctx, batchID)
}

func (s *requestCLIDedupDeleteStore) DeleteDedupedBatches(batchIDs []string) (int64, error) {
	return s.contextStore.DeleteDedupedBatchesContext(s.ctx, batchIDs)
}

func (s *requestCLIDedupDeleteStore) BackupDatabase(dst string) error {
	return s.contextStore.BackupDatabaseContext(s.ctx, dst)
}

func (s *Server) cliStore() (CLIStore, *apiwire.HTTPError) {
	cliStore, ok := s.store.(CLIStore)
	if !ok {
		return nil, cliStoreUnavailableError()
	}
	return cliStore, nil
}

func cliStoreUnavailableError() *apiwire.HTTPError {
	return apiwire.NewHTTPError(
		http.StatusServiceUnavailable,
		"cli_store_unavailable",
		"CLI archive operations are not available",
	)
}

func cliDedupStoreUnavailableError() *apiwire.HTTPError {
	return apiwire.NewHTTPError(
		http.StatusServiceUnavailable,
		"cli_dedup_store_unavailable",
		"CLI dedup delete operations are not available",
	)
}

type cliStatsResponse struct {
	Stats            StatsResponse `json:"stats"`
	ScopeLabel       string        `json:"scope_label,omitempty"`
	ScopeSourceCount int           `json:"scope_source_count,omitzero"`
}

type cliInitDBResponse struct {
	Stats  StatsResponse `json:"stats"`
	Notice string        `json:"notice,omitempty"`
}

type cliCacheStatsResponse = cacheops.CacheStats

type CLICacheBuildEvent struct {
	Type  string `json:"type"`
	Data  string `json:"data,omitempty"`
	Error string `json:"error,omitempty"`
}

type CLISyncRequest struct {
	RecoverExpiredHistory bool
	Full                  bool
	BuildCache            bool
	NoBuildCache          bool
	Email                 string
	SourceID              int64
	SourceIDSet           bool
	Query                 string
	NoResume              bool
	RefreshLabels         bool
	Before                string
	After                 string
	Limit                 int
	OperationID           string
	YieldGate             func() bool `json:"-"`
	Folders               []string
	SkipFolders           []string
}

type CLISyncEvent struct {
	Type  string `json:"type"`
	Data  string `json:"data,omitempty"`
	Error string `json:"error,omitempty"`
}

type CLIVerifyRequest struct {
	Email       string
	SampleSize  int
	SkipDBCheck bool
	JSON        bool
}

type CLIVerifyEvent struct {
	Type  string `json:"type"`
	Data  string `json:"data,omitempty"`
	Error string `json:"error,omitempty"`
}

type CLIRepairEncodingEvent struct {
	Type  string `json:"type"`
	Data  string `json:"data,omitempty"`
	Error string `json:"error,omitempty"`
}

type CLIRepairMessageRequest struct {
	Reference string `json:"reference,omitempty"`
	SourceID  int64  `json:"source_id,omitzero"`
	Audit     bool   `json:"audit,omitzero"`
	JSON      bool   `json:"json,omitzero"`
}

type CLIRepairMessageEvent struct {
	Type  string `json:"type"`
	Data  string `json:"data,omitempty"`
	Error string `json:"error,omitempty"`
}

type CLIRunRequest struct {
	RunID        string            `json:"run_id,omitempty"`
	Args         []string          `json:"args"`
	Env          map[string]string `json:"env,omitempty"`
	Cwd          string            `json:"cwd,omitempty"`
	GrantDecided bool              `json:"-"`
	// Grant carries the authenticated agent grant when classified AuthModeDelegated. Never decoded from the wire.
	Grant *agentgrant.Grant `json:"-"`
}

type CLIAddCalendarPlanRequest struct {
	Email            string `json:"email"`
	OAuthApp         string `json:"oauth_app,omitempty"`
	OAuthAppExplicit bool   `json:"oauth_app_explicit,omitzero"`
	Headless         bool   `json:"headless,omitzero"`
	Write            bool   `json:"write,omitzero"`
}

type CLIAddCalendarPlanResponse struct {
	NeedsScopeEscalation bool     `json:"needs_scope_escalation"`
	Headline             string   `json:"headline,omitempty"`
	BodyLines            []string `json:"body_lines,omitempty"`
	CancelHint           string   `json:"cancel_hint,omitempty"`
	// OAuthApp and NeedsClientCheck let the frontend CLI run browser
	// authorization client-side before proxying: the resolved OAuth app
	// binding and whether the stored token must match that app's client.
	// OAuthAppResolved is always true from daemons that resolve the
	// binding; false marks an older daemon whose stored named app is
	// unknown, so the frontend must not authorize with the default app.
	OAuthApp         string `json:"oauth_app,omitempty"`
	OAuthAppResolved bool   `json:"oauth_app_resolved,omitzero"`
	NeedsClientCheck bool   `json:"needs_client_check,omitzero"`
}

type CLIEmbeddingsPlanRequest struct {
	Operation    string `json:"operation"`
	GenerationID int64  `json:"generation_id"`
	Force        bool   `json:"force,omitzero"`
}

type CLIEmbeddingsPlanResponse struct {
	NeedsConfirmation bool   `json:"needs_confirmation"`
	Prompt            string `json:"prompt,omitempty"`
}

type CLIDeleteStagedPlanRequest struct {
	BatchID             string `json:"batch_id,omitempty"`
	Permanent           bool   `json:"permanent,omitzero"`
	Yes                 bool   `json:"yes,omitzero"`
	DryRun              bool   `json:"dry_run,omitzero"`
	List                bool   `json:"list,omitzero"`
	Account             string `json:"account,omitempty"`
	SourceID            *int64 `json:"source_id,omitzero" nullable:"false"`
	RemoteDeleteEnabled bool   `json:"remote_delete_enabled,omitzero"`
}

type CLIDeleteStagedPlanResponse struct {
	Stdout                    string   `json:"stdout,omitempty"`
	NeedsExecution            bool     `json:"needs_execution"`
	NeedsConfirmation         bool     `json:"needs_confirmation"`
	ConfirmationMode          string   `json:"confirmation_mode,omitempty"`
	PlannedBatchIDs           []string `json:"planned_batch_ids,omitempty"`
	PlanFingerprint           string   `json:"plan_fingerprint,omitempty"`
	ResolvedSourceID          *int64   `json:"resolved_source_id,omitzero" nullable:"false"`
	NeedsScopeEscalation      bool     `json:"needs_scope_escalation,omitzero"`
	ScopeEscalationHeadline   string   `json:"scope_escalation_headline,omitempty"`
	ScopeEscalationBodyLines  []string `json:"scope_escalation_body_lines,omitempty"`
	ScopeEscalationCancelHint string   `json:"scope_escalation_cancel_hint,omitempty"`
	// ScopeEscalationAccount, ScopeEscalationSourceType and ScopeEscalationOAuthApp
	// let the frontend CLI authorize before starting the daemon subprocess.
	ScopeEscalationAccount    string `json:"scope_escalation_account,omitempty"`
	ScopeEscalationSourceType string `json:"scope_escalation_source_type,omitempty"`
	ScopeEscalationOAuthApp   string `json:"scope_escalation_oauth_app,omitempty"`
	BlockedError              string `json:"blocked_error,omitempty"`
	RemoteDeleteEnvVar        string `json:"remote_delete_env_var,omitempty"`
}

type CLIDeletionManifestResponse struct {
	ID           string `json:"id"`
	MessageCount int    `json:"message_count"`
}

type CLIDeduplicatePlanRequest struct {
	PlanProtocol               string `json:"plan_protocol" enum:"explicit-backfill-v1"`
	Account                    string `json:"account,omitempty"`
	Collection                 string `json:"collection,omitempty"`
	Prefer                     string `json:"prefer,omitempty"`
	ContentHash                bool   `json:"content_hash,omitzero"`
	DeleteDupsFromSourceServer bool   `json:"delete_dups_from_source_server,omitzero"`
}

type CLIDeduplicatePlanResponse struct {
	PrefixStdout string                   `json:"prefix_stdout,omitempty"`
	Items        []CLIDeduplicatePlanItem `json:"items"`
	FooterStdout string                   `json:"footer_stdout,omitempty"`
}

type CLIDeduplicatePlanItem struct {
	SourceID             int64  `json:"source_id,omitzero"`
	ScopeLabel           string `json:"scope_label,omitempty"`
	ScopeIsCollection    bool   `json:"scope_is_collection,omitzero"`
	Stdout               string `json:"stdout,omitempty"`
	DuplicateMessages    int    `json:"duplicate_messages,omitzero"`
	PendingBackfillCount int64  `json:"pending_backfill_count,omitzero"`
	PlanFingerprint      string `json:"plan_fingerprint,omitempty"`
	NeedsConfirmation    bool   `json:"needs_confirmation"`
}

type CLIRunEvent struct {
	Type  string `json:"type"`
	Data  string `json:"data,omitempty"`
	Error string `json:"error,omitempty"`
}

type cliDeleteDedupedScopeRequest struct {
	BatchIDs  []string `json:"batch_ids,omitempty"`
	AllHidden bool     `json:"all_hidden,omitzero"`
}

type cliDeleteDedupedPlanRequest struct {
	BatchIDs  []string `json:"batch_ids,omitempty"`
	AllHidden bool     `json:"all_hidden,omitzero"`
}

func (r cliDeleteDedupedPlanRequest) scope() cliDeleteDedupedScopeRequest {
	return cliDeleteDedupedScopeRequest(r)
}

type cliDeleteDedupedExecuteRequest struct {
	BatchIDs           []string                        `json:"batch_ids,omitempty"`
	AllHidden          bool                            `json:"all_hidden,omitzero"`
	NoBackup           bool                            `json:"no_backup,omitzero"`
	ExpectedTotal      *int64                          `json:"expected_total" nullable:"false"`
	ExpectedBatchCount *int64                          `json:"expected_batch_count" nullable:"false"`
	ExpectedBatches    []cliDeleteDedupedBatchResponse `json:"expected_batches"`
}

func (r cliDeleteDedupedExecuteRequest) scope() cliDeleteDedupedScopeRequest {
	return cliDeleteDedupedScopeRequest{
		BatchIDs:  r.BatchIDs,
		AllHidden: r.AllHidden,
	}
}

type cliDeleteDedupedBatchResponse struct {
	ID    string `json:"id"`
	Count int64  `json:"count"`
}

type cliDeleteDedupedPlanResponse struct {
	Total      int64                           `json:"total"`
	BatchCount int64                           `json:"batch_count"`
	Batches    []cliDeleteDedupedBatchResponse `json:"batches,omitempty"`
}

type cliDeleteDedupedExecuteResponse struct {
	Deleted    int64  `json:"deleted"`
	BatchCount int64  `json:"batch_count"`
	BackupPath string `json:"backup_path,omitempty"`
}

type cliSearchResponse struct {
	Conversations    []ConversationHit      `json:"conversations,omitzero"`
	HasMore          bool                   `json:"has_more,omitzero"`
	Hints            []query.SearchHint     `json:"hints,omitempty"`
	HybridAvailable  bool                   `json:"hybrid_available,omitzero"`
	Results          []query.MessageSummary `json:"results"`
	ScopeLabel       string                 `json:"scope_label,omitempty"`
	ScopeSourceCount int                    `json:"scope_source_count,omitzero"`
	// IndexBuilt/IndexedMessages are only set by daemons that built the FTS
	// index synchronously inside the request (pre-0.18); current daemons
	// build in the background and report IndexState instead. Kept in the
	// schema so new CLIs understand old daemons.
	IndexBuilt      bool  `json:"index_built,omitzero"`
	IndexedMessages int64 `json:"indexed_messages,omitzero"`
	// IndexState is checking, building, or awaiting_owner when repair needs owner authority.
	IndexState string `json:"index_state,omitempty"`
}

// CLI search index states reported in cliSearchResponse.IndexState.
const (
	cliSearchIndexStateUnverified    = "unverified"
	cliSearchIndexStateChecking      = "checking"
	cliSearchIndexStateBuilding      = "building"
	cliSearchIndexStateAwaitingOwner = "awaiting_owner"
)

type CLIQueryMessageSummary query.MessageSummary

type cliAccountsResponse struct {
	Accounts []cliAccountResponse `json:"accounts"`
	// VirtualAccountsUnavailable reports that the catalog read failed, timed
	// out, or was served from an earlier snapshot. Accounts then carry the
	// last known virtual_accounts, if any, which can miss identities confirmed
	// since, so absence from them does not prove an address is unknown.
	VirtualAccountsUnavailable bool `json:"virtual_accounts_unavailable,omitempty"`
}

// virtualAccountLister reads the virtual account catalog. Its freshness
// depends on the confirmed identities, so a store that offers the catalog
// also reports the revision that changes when one is added or removed or any
// transaction rewrites a message's attribution.
type virtualAccountLister interface {
	ListVirtualAccountsContext(ctx context.Context) (map[int64][]store.VirtualAccount, error)
	AccountCatalogRevisionContext(ctx context.Context) (int64, error)
}

// virtualAccountCatalogFreshFor is how long a completed catalog read serves
// as current. Confirming or removing an identity starts a new read at once.
const virtualAccountCatalogFreshFor = 2 * time.Minute

// virtualAccountCatalogVersion is the catalog revision a read depends on, so a
// read from before an identity or attribution change is never fresh.
func (s *Server) virtualAccountCatalogVersion(ctx context.Context, lister virtualAccountLister) string {
	revision, err := lister.AccountCatalogRevisionContext(ctx)
	if err != nil {
		s.logger.Warn("reading account catalog revision", "error", err)
		return ""
	}
	return strconv.FormatInt(revision, 10)
}

type cliCollectionsResponse struct {
	Collections []cliCollectionResponse `json:"collections"`
}

type cliCollectionEnvelope struct {
	Collection cliCollectionResponse `json:"collection"`
}

type cliIdentitiesResponse struct {
	Rows []cliIdentityRowResponse `json:"rows"`
}

type cliIdentityAddResponse = identityops.AddResult
type cliIdentityRemoveResponse = identityops.RemoveResult

type cliRebuildFTSEvent struct {
	Type    string `json:"type"`
	Done    int64  `json:"done,omitzero"`
	Total   int64  `json:"total,omitzero"`
	Indexed int64  `json:"indexed,omitzero"`
	Error   string `json:"error,omitempty"`
}

const (
	cliErrorMessageNotFound    = "message_not_found"
	cliErrorMessageHidden      = "message_hidden"
	cliErrorRawMessageNotFound = "raw_message_not_found"
)

var errMutuallyExclusiveScope = errors.New("account and collection are mutually exclusive")

type cliRequestError struct {
	code    string
	message string
}

func (e *cliRequestError) Error() string {
	if e == nil {
		return ""
	}
	return e.message
}

func newCLIRequestError(message string) *cliRequestError {
	return &cliRequestError{code: "invalid_dedup_delete", message: message}
}

type operationErrorPolicy struct {
	InvalidCode    string
	NotFoundCode   string
	NotFoundStatus int
	InternalLog    string
}

var (
	collectionOperationErrorPolicy = operationErrorPolicy{
		InvalidCode:    "invalid_collection",
		NotFoundCode:   "not_found",
		NotFoundStatus: http.StatusNotFound,
		InternalLog:    "failed CLI collection operation",
	}
	identityOperationErrorPolicy = operationErrorPolicy{
		InvalidCode:    "invalid_identity",
		NotFoundCode:   "identity_not_found",
		NotFoundStatus: http.StatusBadRequest,
		InternalLog:    "failed CLI identity operation",
	}
	scopeOperationErrorPolicy = operationErrorPolicy{
		InvalidCode:    "invalid_scope",
		NotFoundCode:   "invalid_scope",
		NotFoundStatus: http.StatusBadRequest,
		InternalLog:    "failed to resolve CLI scope",
	}
	deduplicatePlanOperationErrorPolicy = operationErrorPolicy{
		InvalidCode:    "deduplicate_plan_failed",
		NotFoundCode:   "deduplicate_plan_failed",
		NotFoundStatus: http.StatusBadRequest,
		InternalLog:    "failed CLI deduplicate planning",
	}
	accountOperationErrorPolicy = operationErrorPolicy{
		InvalidCode:    "invalid_account",
		NotFoundCode:   "account_not_found",
		NotFoundStatus: http.StatusNotFound,
		InternalLog:    "failed CLI account operation",
	}
)

type cliCollectionResponse struct {
	ID                 int64                         `json:"id"`
	Name               string                        `json:"name"`
	Description        string                        `json:"description,omitempty"`
	CreatedAt          time.Time                     `json:"created_at"`
	SourceIDs          []int64                       `json:"source_ids"`
	MessageCount       int64                         `json:"message_count"`
	SourceDeletedCount int64                         `json:"source_deleted_count"`
	Sources            []cliCollectionSourceResponse `json:"sources,omitempty"`
}

type cliCollectionSourceResponse struct {
	ID          int64  `json:"id"`
	Identifier  string `json:"identifier"`
	DisplayName string `json:"display_name,omitempty"`
}

type cliIdentityRowResponse struct {
	Account     string     `json:"account"`
	SourceID    int64      `json:"source_id"`
	SourceType  string     `json:"source_type"`
	Identifier  string     `json:"identifier,omitempty"`
	Signals     []string   `json:"signals"`
	ConfirmedAt *time.Time `json:"confirmed_at,omitempty"`
	None        bool       `json:"none,omitzero"`
}

type cliAccountResponse struct {
	ID                 int64      `json:"id"`
	Email              string     `json:"email"`
	Type               string     `json:"type"`
	DisplayName        string     `json:"display_name"`
	OAuthApp           string     `json:"oauth_app,omitempty"`
	AuthMethod         string     `json:"auth_method,omitempty"`
	MessageCount       int64      `json:"message_count"`
	SourceDeletedCount int64      `json:"source_deleted_count"`
	LastSync           *time.Time `json:"last_sync"`
	// VirtualAccounts lists the source's confirmed identities and its
	// unattributed rows, each with live counts, for account pickers.
	VirtualAccounts    []store.VirtualAccount `json:"virtual_accounts,omitempty"`
	Identifier         string                 `json:"identifier"`
	Alias              string                 `json:"alias"`
	HistoryOnly        bool                   `json:"history_only"`
	ReanchorRequired   bool                   `json:"reanchor_required"`
	Retired            bool                   `json:"retired"`
	MergedIntoSourceID int64                  `json:"merged_into_source_id"`
}

type cliMessageResponse struct {
	senderclass.Readout

	IsDraft   bool                    `json:"is_draft,omitzero"`
	IsEdited  bool                    `json:"is_edited,omitzero"`
	Reactions []store.MessageReaction `json:"reactions,omitempty"`

	ImportedRecords  []mailrecords.ImportedRecord `json:"imported_records,omitempty"`
	LinkedMessageIDs []int64                      `json:"linked_message_ids,omitempty"`
	RawVersions      []store.MessageRawVersion    `json:"raw_versions,omitempty" doc:"Earlier raw payloads replaced by later writes, oldest first"`

	SenderAuth           *senderauth.Verdict       `json:"sender_auth,omitempty"`
	ReplyToMessageID     *int64                    `json:"reply_to_message_id,omitempty"`
	RelatedMessageID     *int64                    `json:"related_message_id,omitempty"`
	Calendar             *store.CalendarProjection `json:"calendar,omitempty"`
	ID                   int64                     `json:"id"`
	SourceMessageID      string                    `json:"source_message_id"`
	RFC822MessageID      string                    `json:"rfc822_message_id,omitempty"`
	ConversationID       int64                     `json:"conversation_id"`
	SourceConversationID string                    `json:"source_conversation_id"`
	Subject              string                    `json:"subject"`
	MessageType          string                    `json:"message_type,omitempty"`
	Snippet              string                    `json:"snippet"`
	SentAt               time.Time                 `json:"sent_at"`
	ReceivedAt           *time.Time                `json:"received_at"`
	DeletedAt            *time.Time                `json:"deleted_at"`
	SizeEstimate         int64                     `json:"size_estimate"`
	HasAttachments       bool                      `json:"has_attachments"`
	HiddenTextPresent    bool                      `json:"hidden_text_present"`
	From                 []cliMessageAddress       `json:"from"`
	To                   []cliMessageAddress       `json:"to"`
	Cc                   []cliMessageAddress       `json:"cc"`
	Bcc                  []cliMessageAddress       `json:"bcc"`
	Labels               []string                  `json:"labels"`
	Attachments          []cliMessageAttachment    `json:"attachments"`
	BodyText             string                    `json:"body_text"`
	BodyHTML             string                    `json:"body_html"`
}

type cliMessageAddress struct {
	Email string `json:"email"`
	Name  string `json:"name"`
}

type cliMessageAttachment struct {
	Docbank     []store.DocbankAttachmentRef `json:"docbank,omitempty"`
	ID          int64                        `json:"id"`
	Filename    string                       `json:"filename"`
	MimeType    string                       `json:"mime_type"`
	Size        int64                        `json:"size"`
	ContentHash string                       `json:"content_hash"`
	URL         string                       `json:"url,omitempty"`
}

type cliScope struct {
	Account    collectionops.Scope
	Collection *store.CollectionWithSources
}

func (s cliScope) sourceIDs() []int64 {
	if s.Collection != nil {
		return append([]int64(nil), s.Collection.SourceIDs...)
	}
	return s.Account.SourceIDs()
}

func (s cliScope) displayName() string {
	switch {
	case s.Collection != nil:
		return s.Collection.Name
	case s.Account.Source != nil:
		return s.Account.Source.Identifier
	case len(s.Account.AdditionalSourceIDs) > 0:
		return s.Account.Input
	}
	return ""
}

func (s *Server) handleCLIStats(w http.ResponseWriter, r *http.Request) {
	if agentReadScoped(r) {
		s.agentScopedStats(w, r, true)
		return
	}
	if s.store == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "store_unavailable", "Database not available")
		return
	}

	account := r.URL.Query().Get("account")
	collection := r.URL.Query().Get("collection")
	if account == "" && collection == "" && !r.URL.Query().Has("source_id") {
		stats, err := s.getStats(r.Context())
		if err != nil {
			if apiwire.WriteIfContextError(w, err) {
				return
			}
			s.logger.Error("failed to get CLI stats", "error", err)
			apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve statistics")
			return
		}
		apiwire.WriteJSON(w, http.StatusOK, cliStatsResponse{
			Stats: statsResponseFromStore(stats),
		})
		return
	}

	cliStore, apiErr := s.cliStore()
	if apiErr != nil {
		apiwire.WriteHTTPError(w, apiErr)
		return
	}
	cliStore = bindCLIStoreContext(r.Context(), cliStore)

	scope, err := resolveCLIReadScope(r, cliStore, account, collection)
	if err != nil {
		apiwire.WriteHTTPError(w, s.cliScopeError(err))
		return
	}
	sourceIDs := scope.sourceIDs()
	if len(sourceIDs) == 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "empty_scope", cliEmptyScopeMessage(account, collection))
		return
	}

	stats, err := getCLIStatsForScope(r.Context(), cliStore, sourceIDs)
	if err != nil {
		if apiwire.WriteIfContextError(w, err) {
			return
		}
		s.logger.Error("failed to get scoped CLI stats", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve statistics")
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, cliStatsResponse{
		Stats:            statsResponseFromStore(stats),
		ScopeLabel:       scope.displayName(),
		ScopeSourceCount: len(sourceIDs),
	})
}

func (s *Server) handleCLIInitDB(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "store_unavailable", "Database not available")
		return
	}

	migrator, ok := s.store.(CLIStartupMigrationStore)
	if !ok {
		apiwire.WriteHTTPError(w, cliStoreUnavailableError())
		return
	}

	var legacyIdentityAddresses []string
	if s.cfg != nil {
		legacyIdentityAddresses = s.cfg.Identity.Addresses
	}
	migration, err := migrator.RunStartupMigrationsContext(r.Context(), legacyIdentityAddresses)
	if err != nil {
		if apiwire.WriteIfContextError(w, err) {
			return
		}
		s.logger.Error("startup migration failed", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "startup_migration_failed", "Startup migrations failed")
		return
	}
	switch {
	case migration.Deferred:
		s.logger.Info("legacy [identity] block in config detected (migration deferred until a source exists)",
			"address_count", migration.AddressCount,
			"hint", "run 'msgvault add-account ...' to create a source; the migration will retry on the next command")
	case migration.Applied:
		s.logger.Info("legacy identity migrated",
			"addresses", migration.AddressCount,
			"sources", migration.SourceCount)
	}

	stats, err := s.getStats(r.Context())
	if err != nil {
		if apiwire.WriteIfContextError(w, err) {
			return
		}
		s.logger.Error("failed to get CLI init-db stats", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve statistics")
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, cliInitDBResponse{
		Stats:  statsResponseFromStore(stats),
		Notice: migration.Notice,
	})
}

func (s *Server) handleCLICacheStats(w http.ResponseWriter, r *http.Request) {
	if s.cfg == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "config_unavailable", "Config not available")
		return
	}
	stats, err := cacheops.CollectStats(r.Context(), s.cfg.AnalyticsDir())
	if err != nil {
		s.logger.Error("failed to get CLI cache stats", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "cache_stats_failed", err.Error())
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, stats)
}

func (s *Server) handleCLIBuildCache(w http.ResponseWriter, r *http.Request) {
	builder, ok := s.store.(CLICacheBuilder)
	if !ok {
		apiwire.WriteHTTPError(w, cliStoreUnavailableError())
		return
	}

	fullRebuild := false
	if raw := r.URL.Query().Get("full_rebuild"); raw != "" {
		parsed, err := strconv.ParseBool(raw)
		if err != nil {
			apiwire.WriteError(w, http.StatusBadRequest, "invalid_full_rebuild", "full_rebuild must be a boolean")
			return
		}
		fullRebuild = parsed
	}

	writeEvent := newCLINDJSONEventWriter[CLICacheBuildEvent](w)
	writeErr := builder.BuildCLICache(r.Context(), fullRebuild, writeEvent)
	if writeErr != nil {
		s.logger.Error("failed to build CLI analytics cache", "error", writeErr)
		if err := writeEvent(CLICacheBuildEvent{Type: cliStreamEventTypeError, Error: writeErr.Error()}); err != nil {
			s.logger.Error("failed to stream CLI build-cache error event", "error", err)
		}
		return
	}
	if err := writeEvent(CLICacheBuildEvent{Type: cliStreamEventTypeComplete}); err != nil {
		s.logger.Error("failed to stream CLI build-cache completion event", "error", err)
	}
}

func (s *Server) handleCLISync(w http.ResponseWriter, r *http.Request) {
	s.handleCLISyncWithMode(w, r, false)
}

func (s *Server) handleCLISyncFull(w http.ResponseWriter, r *http.Request) {
	s.handleCLISyncWithMode(w, r, true)
}

func (s *Server) handleCLISyncWithMode(w http.ResponseWriter, r *http.Request, full bool) {
	runner, ok := s.store.(CLISyncRunner)
	if !ok {
		apiwire.WriteHTTPError(w, cliStoreUnavailableError())
		return
	}
	req, apiErr := parseCLISyncRequest(r, full)
	if apiErr != nil {
		apiwire.WriteHTTPError(w, apiErr)
		return
	}

	writeEvent := newCLINDJSONEventWriter[CLISyncEvent](w)
	if err := runner.RunCLISync(r.Context(), req, writeEvent); err != nil {
		s.logger.Error("failed to run CLI sync", "full", full, "error", err)
		if writeErr := writeEvent(CLISyncEvent{Type: cliStreamEventTypeError, Error: err.Error()}); writeErr != nil {
			s.logger.Error("failed to stream CLI sync error event", "error", writeErr)
		}
		return
	}
	if err := writeEvent(CLISyncEvent{Type: cliStreamEventTypeComplete}); err != nil {
		s.logger.Error("failed to stream CLI sync completion event", "error", err)
	}
}

func parseCLISyncRequest(r *http.Request, full bool) (CLISyncRequest, *apiwire.HTTPError) {
	values := r.URL.Query()
	req := CLISyncRequest{
		Full:   full,
		Email:  values.Get("email"),
		Query:  values.Get("query"),
		Before: values.Get("before"),
		After:  values.Get("after"),
	}
	if raw, present := values["recover_expired_history"]; present {
		if full || len(raw) != 1 {
			return CLISyncRequest{}, apiwire.NewHTTPError(http.StatusBadRequest, "invalid_recover_expired_history", "recover_expired_history requires incremental sync and one boolean")
		}
		value, err := strconv.ParseBool(raw[0])
		if err != nil {
			return CLISyncRequest{}, apiwire.NewHTTPError(http.StatusBadRequest, "invalid_recover_expired_history", "recover_expired_history must be a boolean")
		}
		req.RecoverExpiredHistory = value
	}
	for _, flag := range []struct {
		name  string
		value *bool
	}{
		{name: "build-cache", value: &req.BuildCache},
		{name: "no-build-cache", value: &req.NoBuildCache},
	} {
		if raw, present := values[flag.name]; present {
			if len(raw) != 1 {
				return CLISyncRequest{}, apiwire.NewHTTPError(http.StatusBadRequest, "invalid_cache_flags", "Cache flags must appear once")
			}
			parsed, err := strconv.ParseBool(raw[0])
			if err != nil {
				return CLISyncRequest{}, apiwire.NewHTTPError(http.StatusBadRequest, "invalid_cache_flags", "Cache flags must be booleans")
			}
			*flag.value = parsed
		}
	}
	if req.BuildCache && req.NoBuildCache {
		return CLISyncRequest{}, apiwire.NewHTTPError(http.StatusBadRequest, "invalid_cache_flags", "--build-cache and --no-build-cache are mutually exclusive")
	}
	if rawSourceID, sourceIDSet := values["source_id"]; sourceIDSet {
		if len(rawSourceID) != 1 {
			return CLISyncRequest{}, apiwire.NewHTTPError(
				http.StatusBadRequest,
				"invalid_source_id",
				"source_id must be specified exactly once",
			)
		}
		sourceID, err := strconv.ParseInt(rawSourceID[0], 10, 64)
		if err != nil || sourceID <= 0 {
			return CLISyncRequest{}, apiwire.NewHTTPError(
				http.StatusBadRequest,
				"invalid_source_id",
				"source_id must be a positive integer",
			)
		}
		if req.Email != "" {
			return CLISyncRequest{}, apiwire.NewHTTPError(
				http.StatusBadRequest,
				"invalid_source_selector",
				"email and source_id are mutually exclusive",
			)
		}
		req.SourceID = sourceID
		req.SourceIDSet = true
	}
	for _, v := range values["folder"] {
		if v != "" {
			req.Folders = append(req.Folders, v)
		}
	}
	for _, v := range values["skip-folder"] {
		if v != "" {
			req.SkipFolders = append(req.SkipFolders, v)
		}
	}
	if rawNoResume := values.Get("noresume"); rawNoResume != "" {
		noResume, err := strconv.ParseBool(rawNoResume)
		if err != nil {
			return CLISyncRequest{}, apiwire.NewHTTPError(
				http.StatusBadRequest,
				"invalid_noresume",
				"noresume must be a boolean",
			)
		}
		req.NoResume = noResume
	}
	if rawLimit := values.Get("limit"); rawLimit != "" {
		limit, err := strconv.Atoi(rawLimit)
		if err != nil || limit < 0 {
			return CLISyncRequest{}, apiwire.NewHTTPError(
				http.StatusBadRequest,
				"invalid_limit",
				"limit must be a non-negative integer",
			)
		}
		req.Limit = limit
	}
	if raw, present := values["refresh_labels"]; present {
		if len(raw) != 1 {
			return CLISyncRequest{}, apiwire.NewHTTPError(http.StatusBadRequest, "invalid_refresh_labels", "refresh_labels must appear once")
		}
		refresh, err := strconv.ParseBool(raw[0])
		if err != nil {
			return CLISyncRequest{}, apiwire.NewHTTPError(http.StatusBadRequest, "invalid_refresh_labels", "refresh_labels must be a boolean")
		}
		req.RefreshLabels = refresh
	}
	if req.RefreshLabels {
		if !full {
			return CLISyncRequest{}, apiwire.NewHTTPError(http.StatusBadRequest, "invalid_refresh_labels", "label refresh requires sync-full")
		}
		if (strings.TrimSpace(req.Email) == "" && !req.SourceIDSet) || len(values["email"]) > 1 || (req.SourceIDSet && values.Has("email")) {
			return CLISyncRequest{}, apiwire.NewHTTPError(http.StatusBadRequest, "invalid_source_selector", "label refresh requires one explicit Gmail account or source_id")
		}
		if slices.ContainsFunc([]string{"query", "before", "after", "folder", "skip-folder"}, values.Has) {
			return CLISyncRequest{}, apiwire.NewHTTPError(http.StatusBadRequest, "invalid_refresh_labels", "label refresh requires an unfiltered full sync")
		}
		if raw, present := values["limit"]; present && (len(raw) != 1 || raw[0] == "" || req.Limit != 0) {
			return CLISyncRequest{}, apiwire.NewHTTPError(http.StatusBadRequest, "invalid_refresh_labels", "label refresh requires an unlimited full sync")
		}
	}
	return req, nil
}

func (s *Server) handleCLIVerify(w http.ResponseWriter, r *http.Request) {
	runner, ok := s.store.(CLIVerifyRunner)
	if !ok {
		apiwire.WriteHTTPError(w, cliStoreUnavailableError())
		return
	}
	req, apiErr := parseCLIVerifyRequest(r)
	if apiErr != nil {
		apiwire.WriteHTTPError(w, apiErr)
		return
	}

	writeEvent := newCLINDJSONEventWriter[CLIVerifyEvent](w)
	if err := runner.RunCLIVerify(r.Context(), req, writeEvent); err != nil {
		s.logger.Error("failed to run CLI verify", "email", req.Email, "error", err)
		if writeErr := writeEvent(CLIVerifyEvent{Type: cliStreamEventTypeError, Error: err.Error()}); writeErr != nil {
			s.logger.Error("failed to stream CLI verify error event", "error", writeErr)
		}
		return
	}
	if err := writeEvent(CLIVerifyEvent{Type: cliStreamEventTypeComplete}); err != nil {
		s.logger.Error("failed to stream CLI verify completion event", "error", err)
	}
}

func parseCLIVerifyRequest(r *http.Request) (CLIVerifyRequest, *apiwire.HTTPError) {
	values := r.URL.Query()
	req := CLIVerifyRequest{
		Email:      values.Get("email"),
		SampleSize: 100,
	}
	if req.Email == "" {
		return CLIVerifyRequest{}, apiwire.NewHTTPError(
			http.StatusBadRequest,
			"invalid_email",
			"email is required",
		)
	}
	if rawSample := values.Get("sample"); rawSample != "" {
		sampleSize, err := strconv.Atoi(rawSample)
		if err != nil || sampleSize < 0 {
			return CLIVerifyRequest{}, apiwire.NewHTTPError(
				http.StatusBadRequest,
				"invalid_sample",
				"sample must be a non-negative integer",
			)
		}
		req.SampleSize = sampleSize
	}
	if rawSkipDBCheck := values.Get("skip_db_check"); rawSkipDBCheck != "" {
		skipDBCheck, err := strconv.ParseBool(rawSkipDBCheck)
		if err != nil {
			return CLIVerifyRequest{}, apiwire.NewHTTPError(
				http.StatusBadRequest,
				"invalid_skip_db_check",
				"skip_db_check must be a boolean",
			)
		}
		req.SkipDBCheck = skipDBCheck
	}
	if rawJSON := values.Get("json"); rawJSON != "" {
		jsonOutput, err := strconv.ParseBool(rawJSON)
		if err != nil {
			return CLIVerifyRequest{}, apiwire.NewHTTPError(
				http.StatusBadRequest,
				"invalid_json",
				"json must be a boolean",
			)
		}
		req.JSON = jsonOutput
	}
	return req, nil
}

func (s *Server) handleCLIRepairEncoding(w http.ResponseWriter, r *http.Request) {
	runner, ok := s.store.(CLIRepairEncodingRunner)
	if !ok {
		apiwire.WriteHTTPError(w, cliStoreUnavailableError())
		return
	}

	writeEvent := newCLINDJSONEventWriter[CLIRepairEncodingEvent](w)
	if err := runner.RunCLIRepairEncoding(r.Context(), writeEvent); err != nil {
		s.logger.Error("failed to run CLI repair-encoding", "error", err)
		if writeErr := writeEvent(CLIRepairEncodingEvent{Type: cliStreamEventTypeError, Error: err.Error()}); writeErr != nil {
			s.logger.Error("failed to stream CLI repair-encoding error event", "error", writeErr)
		}
		return
	}
	if err := writeEvent(CLIRepairEncodingEvent{Type: cliStreamEventTypeComplete}); err != nil {
		s.logger.Error("failed to stream CLI repair-encoding completion event", "error", err)
	}
}

func (s *Server) handleCLIRepairMessage(w http.ResponseWriter, r *http.Request) {
	runner, ok := s.store.(CLIRepairMessageRunner)
	if !ok {
		apiwire.WriteHTTPError(w, cliStoreUnavailableError())
		return
	}
	var req CLIRepairMessageRequest
	dec := jsontext.NewDecoder(r.Body)
	if err := json.UnmarshalDecode(dec, &req); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
		return
	}
	if !apiwire.RequireSingleJSONValue(w, dec, "invalid_request") {
		return
	}
	req.Reference = strings.TrimSpace(req.Reference)
	if req.Audit {
		if req.Reference != "" {
			apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", "audit does not accept a reference")
			return
		}
	} else if req.Reference == "" {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", "reference is required unless audit is true")
		return
	}
	if req.SourceID < 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", "source_id must be positive")
		return
	}
	if req.JSON && !req.Audit {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", "json requires audit")
		return
	}

	writeEvent := newCLINDJSONEventWriter[CLIRepairMessageEvent](w)
	if err := runner.RunCLIRepairMessage(r.Context(), req, writeEvent); err != nil {
		s.logger.Error("failed to run CLI repair-message", "audit", req.Audit, "source_id", req.SourceID, "error", err)
		if writeErr := writeEvent(CLIRepairMessageEvent{Type: cliStreamEventTypeError, Error: err.Error()}); writeErr != nil {
			s.logger.Error("failed to stream CLI repair-message error event", "error", writeErr)
		}
		return
	}
	if err := writeEvent(CLIRepairMessageEvent{Type: cliStreamEventTypeComplete}); err != nil {
		s.logger.Error("failed to stream CLI repair-message completion event", "error", err)
	}
}

func (s *Server) handleCLIRun(w http.ResponseWriter, r *http.Request) {
	runner, ok := s.store.(CLIRunner)
	if !ok {
		apiwire.WriteHTTPError(w, cliStoreUnavailableError())
		return
	}
	var req CLIRunRequest
	dec := jsontext.NewDecoder(r.Body)
	if err := json.UnmarshalDecode(dec, &req); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
		return
	}
	if !apiwire.RequireSingleJSONValue(w, dec, "invalid_request") {
		return
	}
	if len(req.Args) == 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_args", "args must not be empty")
		return
	}
	req.Args = cligrammar.Legacy(req.Args)
	if !cliRunCommandAllowed(req.Args) {
		apiwire.WriteError(w, http.StatusBadRequest, "command_not_allowed", "command is not allowed through the daemon CLI runner")
		return
	}
	auth := s.requestAuthentication(r)
	if auth.Mode == AuthModeDelegated {
		if !delegatedCLIRunAdmitted(req.Args, auth.Grant) {
			apiwire.WriteError(w, http.StatusBadRequest, "command_not_allowed", "command is not allowed through the daemon CLI runner")
			return
		}
		req.Grant = auth.Grant
	}
	if flag := forwardedCLIPathFlag(r, req.Args); flag != "" {
		apiwire.WriteError(w, http.StatusForbidden, "forwarded_path_forbidden",
			flag+" cannot select a path on the daemon host through a proxy. Run the command directly on the daemon host.")
		return
	}
	if flag := clirun.DaemonFlagIn(req.Args); flag != "" {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_args", flag+" is set by the daemon and is not accepted through the daemon CLI runner")
		return
	}
	if cliRunArgsContainFlag(req.Args, "grant-decided") {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_args", "--grant-decided is not accepted through the daemon CLI runner")
		return
	}
	// A proxied watch would keep a daemon subprocess polling until the
	// request is cancelled; status callers poll the endpoint themselves. Only
	// `embeddings status` has --watch, and a flag can precede the subcommand,
	// so the whole group is checked.
	if req.Args[0] == "embeddings" && cliRunArgsContainFlag(req.Args, "watch") {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_args",
			"--watch is not accepted through the daemon CLI runner; poll GET /api/v1/embeddings/status instead")
		return
	}
	needsOwnerProof := clirun.NeedsOwnerProof(req.Args)
	ownerProven := false
	if proof := r.Header.Get(apiprotocol.DaemonRuntimeTokenHeader); proof != "" {
		if req.Args[0] != "add-account" && !needsOwnerProof || s.shutdownToken == "" ||
			subtle.ConstantTimeCompare([]byte(proof), []byte(s.shutdownToken)) != 1 {
			apiwire.WriteError(w, http.StatusBadRequest, "invalid_grant_preflight", "grant preflight proof is invalid")
			return
		}
		ownerProven = true
		req.GrantDecided = req.Args[0] == "add-account"
	}
	if needsOwnerProof && !ownerProven && auth.Mode == AuthModeLoopback {
		apiwire.WriteError(w, http.StatusForbidden, "owner_proof_required",
			"--"+clirun.InlineCLIPathFlag+" chooses a program for the daemon to run. Run the command with msgvault on the daemon host, or set a server API key and use that.")
		return
	}
	for name := range req.Env {
		if !s.cliRunEnvAllowedForCommand(req.Args, name) {
			apiwire.WriteError(w, http.StatusBadRequest, "env_not_allowed", fmt.Sprintf("env %q is not allowed through the daemon CLI runner", name))
			return
		}
	}

	ctx := r.Context()
	if req.RunID != "" {
		var untrack func()
		var ok bool
		ctx, untrack, ok = s.trackCLIRun(ctx, req.RunID)
		if !ok {
			apiwire.WriteError(w, http.StatusConflict, "run_id_in_use", "Run ID is already in use")
			return
		}
		defer untrack()
	}
	writeEvent := newCLINDJSONEventWriter[CLIRunEvent](w)
	if err := runner.RunCLICommand(s.WithPublishedVectorConfig(ctx), req, writeEvent); err != nil {
		if errors.Is(err, context.Canceled) && ctx.Err() != nil && (req.Args[0] == "import-mbox" || req.Args[0] == "import-pst") {
			if writeErr := writeEvent(CLIRunEvent{Type: "outcome", Data: "interrupted"}); writeErr != nil {
				s.logger.Error("failed to stream CLI run outcome event", "error", writeErr)
			}
		}
		if coded, ok := errors.AsType[*CLIRunCodedError](err); ok {
			s.logger.Error("failed to run CLI command", "command", req.Args[0], "error_code", coded.Code, "cause", coded.Err)
		} else {
			s.logger.Error("failed to run CLI command", "args", RedactedCLIRunArgs(req.Args), "error", err)
		}
		if writeErr := writeEvent(CLIRunEvent{Type: cliStreamEventTypeError, Error: err.Error()}); writeErr != nil {
			s.logger.Error("failed to stream CLI run error event", "error", writeErr)
		}
		return
	}
	if len(req.Args) >= 2 && req.Args[0] == "person" && req.Args[1] == "create" {
		s.refreshIdentityCacheState(r.Context())
	}
	if err := writeEvent(CLIRunEvent{Type: cliStreamEventTypeComplete}); err != nil {
		s.logger.Error("failed to stream CLI run completion event", "error", err)
	}
}

func (s *Server) cliRunEnvAllowedForCommand(args []string, name string) bool {
	if name == clirun.EnvInlineOAuth {
		return len(args) > 0 && args[0] == "add-inline"
	}
	if name == clirun.EnvTelegramLogin {
		return len(args) > 0 && args[0] == "add-telegram"
	}
	if IsCLIRunMessageSend(args) || IsCLIRunDraftCreate(args) || IsCLIRunDraftLifecycle(args) || IsCLIRunDraftSendAs(args) {
		return false
	}
	if len(args) >= 3 && args[0] == cliRunPersonCommand {
		providerCall := args[1] == "provider" && args[2] == "check"
		sweepCall := args[1] == "sweep" && args[2] == "run"
		if sweepCall {
			keyEnv := s.configuredPeopleProviderKeyEnv()
			return keyEnv != "" && keyEnv == name
		}
		if providerCall {
			return s.cliRunSavedProviderCheckEnvAllowed(args, name)
		}
		enrichmentRun := args[1] == "enrichment" && args[2] == "run"
		if enrichmentRun {
			return s.cliRunPersonEnrichmentRunEnvAllowed(args, name)
		}
		if args[1] != "enrichment" || args[2] != "suppress" {
			return false
		}
		flags, ok := cliRunPersonEnrichmentFlags(args[2:])
		return ok && flags.Changed("person") && s.cfg != nil &&
			s.cfg.People.Enrichment.SuppressionKeyEnv != "" &&
			s.cfg.People.Enrichment.SuppressionKeyEnv == name
	}
	if keyEnv := s.configuredPeopleProviderKeyEnv(); keyEnv != "" && keyEnv == name {
		return false
	}
	return s.cliRunEnvAllowed(name)
}

// Local onboarding may supply the selected profile's key for one synthetic
// check. Ordinary checks continue to use daemon-owned credentials.
func (s *Server) cliRunSavedProviderCheckEnvAllowed(args []string, name string) bool {
	flags, ok := cliRunPersonProviderFlags("check", args[3:])
	if !ok || !flags.Changed("if-fingerprint") {
		return false
	}
	sweep, ok := s.currentPeopleSweepConfig()
	if !ok {
		return false
	}
	sweep.Enabled = true
	sweep.Provider = peoplesweep.ProviderSelection{Name: flags.Arg(0)}
	profile, err := sweep.Profile()
	return err == nil && profile.Fingerprint == flags.Lookup("if-fingerprint").Value.String() &&
		profile.Auth != peoplesweep.AuthNone && profile.Credential == peoplesweep.CredentialEnv &&
		profile.CredentialRef == name
}

func (s *Server) cliRunPersonEnrichmentRunEnvAllowed(args []string, name string) bool {
	if s.cfg == nil {
		return false
	}
	if suppressionEnv := s.cfg.People.Enrichment.SuppressionKeyEnv; suppressionEnv != "" && suppressionEnv == name {
		return true
	}
	flags, ok := cliRunPersonEnrichmentFlags(args[2:])
	if !ok {
		return false
	}
	providerName := flags.Lookup("provider").Value.String()
	for _, provider := range s.cfg.People.Enrichment.Providers {
		if provider.Enabled && provider.Name == providerName &&
			provider.APIKeyEnv != "" && provider.APIKeyEnv == name {
			return true
		}
	}
	return false
}

// forwardedCLIPathFlag checks normalized CLI commands before they take the
// operation gate and again at dispatch. Headers can only restrict access,
// so their presence matters even when the peer is outside trusted_proxies.
func forwardedCLIPathFlag(r *http.Request, args []string) string {
	var flag string
	switch {
	case args[0] == "create-subset":
		// Every subset export requires a directory. Checking the command
		// covers all spellings of --output, including combined short flags.
		flag = "--output"
	case clirun.NeedsOwnerProof(args):
		flag = "--" + clirun.InlineCLIPathFlag
	default:
		return ""
	}
	for name := range r.Header {
		name = strings.ToLower(name)
		if name == "forwarded" || strings.HasPrefix(name, "x-forwarded-") || name == "via" || name == "x-real-ip" {
			return flag
		}
	}
	return ""
}

func cliRunArgsContainFlag(args []string, name string) bool {
	flag := "--" + name
	for _, arg := range args {
		if arg == flag || strings.HasPrefix(arg, flag+"=") {
			return true
		}
	}
	return false
}

// RedactedCLIRunArgs hides WhatsApp backup keys and comment replies in logs.
func RedactedCLIRunArgs(args []string) []string {
	var flag string
	switch {
	case len(args) >= 2 && args[0] == "comment" && args[1] == "reply":
		flag = "--body"
	case len(args) >= 1 && args[0] == "import-whatsapp":
		flag = "--key-file"
	default:
		return args
	}
	redacted := slices.Clone(args)
	for i, arg := range redacted {
		switch {
		case arg == flag && i+1 < len(redacted):
			redacted[i+1] = "[redacted]"
		case strings.HasPrefix(arg, flag+"="):
			redacted[i] = flag + "=[redacted]"
		}
	}
	return redacted
}

func (s *Server) handleCLIAddCalendarPlan(w http.ResponseWriter, r *http.Request) {
	planner, ok := s.store.(CLIAddCalendarPlanner)
	if !ok {
		apiwire.WriteHTTPError(w, cliStoreUnavailableError())
		return
	}
	var req CLIAddCalendarPlanRequest
	dec := jsontext.NewDecoder(r.Body)
	if err := json.UnmarshalDecode(dec, &req); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
		return
	}
	if !apiwire.RequireSingleJSONValue(w, dec, "invalid_request") {
		return
	}
	resp, err := planner.PlanCLIAddCalendar(r.Context(), req)
	if err != nil {
		apiwire.WriteHTTPError(w, apiwire.NewHTTPError(http.StatusBadRequest, "calendar_plan_failed", err.Error()))
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, resp)
}

func (s *Server) handleCLIEmbeddingsPlan(w http.ResponseWriter, r *http.Request) {
	planner, ok := s.store.(CLIEmbeddingsPlanner)
	if !ok {
		apiwire.WriteHTTPError(w, cliStoreUnavailableError())
		return
	}
	var req CLIEmbeddingsPlanRequest
	dec := jsontext.NewDecoder(r.Body)
	if err := json.UnmarshalDecode(dec, &req); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
		return
	}
	if !apiwire.RequireSingleJSONValue(w, dec, "invalid_request") {
		return
	}
	resp, err := planner.PlanCLIEmbeddings(s.WithPublishedVectorConfig(r.Context()), req)
	if err != nil {
		apiwire.WriteHTTPError(w, apiwire.NewHTTPError(http.StatusBadRequest, "embeddings_plan_failed", err.Error()))
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, resp)
}

func (s *Server) handleCLIDeleteStagedPlan(w http.ResponseWriter, r *http.Request) {
	planner, ok := s.store.(CLIDeleteStagedPlanner)
	if !ok {
		apiwire.WriteHTTPError(w, cliStoreUnavailableError())
		return
	}
	var req CLIDeleteStagedPlanRequest
	dec := jsontext.NewDecoder(r.Body)
	if err := json.UnmarshalDecode(dec, &req); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
		return
	}
	if !apiwire.RequireSingleJSONValue(w, dec, "invalid_request") {
		return
	}
	resp, err := planner.PlanCLIDeleteStaged(r.Context(), req)
	if err != nil {
		apiwire.WriteHTTPError(w, apiwire.NewHTTPError(http.StatusBadRequest, "delete_staged_plan_failed", err.Error()))
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, resp)
}

func (s *Server) handleCLICreateDeletionManifest(w http.ResponseWriter, r *http.Request) {
	saver, ok := s.store.(CLIDeletionManifestSaver)
	if !ok {
		apiwire.WriteHTTPError(w, cliStoreUnavailableError())
		return
	}
	var manifest deletion.Manifest
	dec := jsontext.NewDecoder(r.Body)
	if err := json.UnmarshalDecode(dec, &manifest); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
		return
	}
	if !apiwire.RequireSingleJSONValue(w, dec, "invalid_request") {
		return
	}
	if err := validateCLIDeletionManifest(&manifest); err != nil {
		apiwire.WriteHTTPError(w, err)
		return
	}
	if err := saver.SaveCLIDeletionManifest(r.Context(), &manifest); err != nil {
		if errors.Is(err, store.ErrIMAPMembershipNotCurrent) {
			apiwire.WriteError(w, http.StatusConflict, "mailbox_not_synced", err.Error())
			return
		}
		s.logger.Error("failed to save CLI deletion manifest", "id", manifest.ID, "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "save_deletion_manifest_failed", "Failed to save deletion manifest")
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, CLIDeletionManifestResponse{
		ID:           manifest.ID,
		MessageCount: len(manifest.GmailIDs),
	})
}

func validateCLIDeletionManifest(manifest *deletion.Manifest) *apiwire.HTTPError {
	if manifest == nil {
		return apiwire.NewHTTPError(http.StatusBadRequest, "invalid_manifest", "Deletion manifest is required")
	}
	if strings.TrimSpace(manifest.ID) == "" {
		return apiwire.NewHTTPError(http.StatusBadRequest, "missing_manifest_id", "Deletion manifest ID is required")
	}
	if err := deletion.ValidateManifestID(manifest.ID); err != nil {
		return apiwire.NewHTTPError(http.StatusBadRequest, "invalid_manifest_id", err.Error())
	}
	if len(manifest.GmailIDs) == 0 {
		return apiwire.NewHTTPError(http.StatusBadRequest, "empty_manifest", "Deletion manifest must include at least one Gmail ID")
	}
	if manifest.Status == "" {
		manifest.Status = deletion.StatusPending
	}
	if manifest.Status != deletion.StatusPending {
		return apiwire.NewHTTPError(http.StatusBadRequest, "invalid_manifest_status", "Deletion manifest status must be pending")
	}
	if manifest.Version == 0 {
		manifest.Version = 1
	}
	if err := manifest.ValidateVersion(); err != nil {
		return apiwire.NewHTTPError(http.StatusBadRequest, "invalid_manifest_version", err.Error())
	}
	if manifest.CreatedBy == "" {
		manifest.CreatedBy = "cli"
	}
	return nil
}

const cliRunPersonCommand = "person"

// cliRunCommandAllowed reports whether a proxied CLI command may run through
// the daemon CLI runner. Most commands are admitted by their leading word
// alone; command groups whose subcommand matters are checked against their
// nested command path. Backup admits only the frozen create path, and person
// admits only the provider consent boundary and sweep operations.

func cliRunCommandAllowed(args []string) bool {
	if len(args) == 0 {
		return false
	}
	if args[0] == "source" {
		if len(args) < 3 {
			return false
		}
		switch args[1] {
		case "facebook-comments", "instagram-comments", "instagram-mentions", "facebook-messages", "instagram-messages":
			return args[2] == "add" || args[2] == "sync"
		case "github", "parcel":
			return args[2] == "sync"
		case "feeds":
			switch args[2] {
			case "add", "list", "remove", "sync":
				return true
			}
		case "caldav":
			return args[2] == "add" || args[2] == "sync"
		}
		return false
	}
	if args[0] == "comment" {
		return len(args) >= 2 && (args[1] == "moderate" || args[1] == "reply")
	}
	// Internal subprocess commands are callable only by their owning public
	// command on the daemon host, never through the generic HTTP runner.
	if len(args) > 1 && strings.HasPrefix(args[1], "__") {
		return false
	}
	// Flags can come before a subcommand, so the first check can miss one. No
	// embeddings command takes an argument like this.
	if args[0] == "embeddings" && slices.ContainsFunc(args, func(arg string) bool { return strings.HasPrefix(arg, "__") }) {
		return false
	}
	if IsCLIRunMessageSend(args) || IsCLIRunDraftCreate(args) {
		return len(args) >= 2
	}
	if IsCLIRunDraftSendAs(args) {
		return len(args) >= 2
	}
	if IsCLIRunDraftLifecycle(args) {
		return len(args) >= 2
	}
	if args[0] == "attachment" {
		return len(args) >= 2 && args[1] == "verify"
	}
	if args[0] == "backup" {
		return len(args) >= 2 && args[1] == "create"
	}
	if args[0] == "doctor" {
		return len(args) >= 2 && args[1] == "fts"
	}
	if args[0] == "deletion" {
		return len(args) >= 2 && (args[1] == "mark" || args[1] == "mark-missing")
	}
	if args[0] == cliRunPersonCommand {
		if len(args) < 3 {
			return false
		}
		if args[1] == "enrichment" {
			return cliRunPersonEnrichmentAllowed(args[2:])
		}
		switch args[1] {
		case "create":
			return cliRunPersonCreateAllowed(args[2:])
		case "provider":
			return cliRunPersonProviderArgsAllowed(args[2], args[3:])
		case "sweep":
			switch args[2] {
			case "run", "status", "history", "show":
				return true
			}
		case "tiers":
			switch args[2] {
			case "preview", "explain":
				return true
			}
		}
		return false
	}
	switch args[0] {
	case "add-account",
		"archive-remote-images",
		"activity",
		"add-beeper",
		"add-matrix",
		"add-telegram",
		"add-calendar",
		"add-circleback",
		"add-chatwoot",
		"add-plaud",
		"add-twenty",
		"add-pocket",
		"add-discord",
		"add-granola",
		"add-omi",
		"add-imap",
		"add-inline",
		"add-muesli",
		"add-hex",
		"add-notion-meetings",
		"add-o365",
		"add-slack",
		"add-synctech-sms-drive",
		"add-teams",
		"add-twilio",
		"add-bland",
		"backfill-beeper-media",
		"backfill-discord-media",
		"backfill-inline-media",
		"backfill-slack-media",
		"backfill-teams-media",
		"build-embeddings",
		"cancel-deletion",
		"create-subset",
		"deduplicate",
		"delete-staged",
		"embeddings",
		"export-discord",
		"export-messages",
		"diagnose-gmail-inventory",
		"gc",
		"import",
		"import-maildir",
		"import-ics",
		"import-eml",
		"import-emlx",
		"import-gvoice",
		"import-imazing-csv",
		"import-imessage",
		"import-mbox",
		"import-messages",
		"import-messenger",
		"import-pst",
		"import-signal",
		"import-slackdump",
		"import-telegram",
		"import-reddit",
		"import-tiktok",
		"import-discord-package",
		"import-linkedin",
		"import-line",
		"import-x",
		"import-synctech-sms",
		"import-whatsapp",
		"list-deletions",
		"list-folders",
		"list-telegram-chats",
		"logs",
		"pack-attachments",
		"purge-excluded-media",
		"policy",
		"repair-attachment-roles",
		"repair-dates",
		"repair-identity",
		"repair-labels",
		"repair-list-ids",
		"repair-senders",
		"repack-attachments",
		"remove-account",
		"repair-derived",
		"show-deletion",
		"sync-beeper",
		"sync-matrix",
		"sync-telegram",
		"sync-calendar",
		"sync-circleback",
		"sync-chatwoot",
		"sync-plaud",
		"sync-twenty",
		"sync-pocket",
		"sync-discord",
		"sync-granola",
		"sync-inline",
		"sync-muesli",
		"sync-hex",
		"sync-omi",
		"sync-notion-meetings",
		"sync-slack",
		"sync-synctech-sms",
		"sync-teams",
		"sync-twilio",
		"sync-bland":
		return true
	default:
		return false
	}
}

// cliRunPersonCreateAllowed admits only the GitHub profile seed of person
// create. The daemon runs it because it holds the token and the caller cannot
// supply the profile; every other create is a daemon REST request.
func cliRunPersonCreateAllowed(args []string) bool {
	flags := clirun.NewFlagSet()
	login := flags.String("github", "", "")
	ifExists := flags.String("if-exists", "", "")
	flags.Bool("json", false, "")
	if clirun.Parse(flags, args) != nil || flags.NArg() != 0 || !githubsync.ValidLogin(*login) {
		return false
	}
	return *ifExists == "" || *ifExists == "error" || *ifExists == "return"
}

func cliRunPersonProviderArgsAllowed(operation string, args []string) bool {
	_, ok := cliRunPersonProviderFlags(operation, args)
	return ok
}

// cliRunPersonProviderFlags parses and checks the arguments of a person
// provider operation, so credential forwarding reads the same values.
func cliRunPersonProviderFlags(operation string, args []string) (*pflag.FlagSet, bool) {
	flags := clirun.NewFlagSet()
	maxPositionals := 1
	switch operation {
	case "list":
		maxPositionals = 0
		flags.Bool("json", false, "")
	case "status":
		flags.Bool("all", false, "")
		flags.Bool("json", false, "")
		flags.Bool("semantic-embeddings", false, "")
	case "consent":
		flags.Bool("yes", false, "")
		flags.Bool("json", false, "")
		flags.Bool("semantic-embeddings", false, "")
	case "revoke":
		flags.Bool("all", false, "")
		flags.Bool("json", false, "")
		flags.Bool("semantic-embeddings", false, "")
		flags.String("if-fingerprint", "", "")
		flags.String("fingerprint", "", "")
	case "history":
		flags.Bool("json", false, "")
		flags.Int("limit", 0, "")
		flags.Int64("person", 0, "")
	case "check":
		flags.Bool("json", false, "")
		flags.String("if-fingerprint", "", "")
	case "reverify":
		flags.Bool("yes", false, "")
		flags.Bool("json", false, "")
	default:
		return nil, false
	}
	if clirun.Parse(flags, args) != nil || flags.NArg() > maxPositionals {
		return nil, false
	}
	for _, profile := range flags.Args() {
		if peoplesweep.ValidateProviderProfileName(profile) != nil {
			return nil, false
		}
	}
	for _, name := range []string{"if-fingerprint", "fingerprint"} {
		if flags.Changed(name) && !validPersonProviderFingerprint(flags.Lookup(name).Value.String()) {
			return nil, false
		}
	}
	// A guarded revoke or check names the profile whose fingerprint it guards.
	return flags, !flags.Changed("if-fingerprint") || flags.NArg() == 1
}

func validPersonProviderFingerprint(fingerprint string) bool {
	if len(fingerprint) != 64 {
		return false
	}
	for _, value := range fingerprint {
		if !strings.ContainsRune("0123456789abcdef", value) {
			return false
		}
	}
	return true
}

func cliRunPersonEnrichmentAllowed(args []string) bool {
	_, ok := cliRunPersonEnrichmentFlags(args)
	return ok
}

// cliRunPersonEnrichmentFlags parses and checks the arguments of a person
// enrichment operation, so credential forwarding reads the same values.
func cliRunPersonEnrichmentFlags(args []string) (*pflag.FlagSet, bool) {
	if len(args) == 0 {
		return nil, false
	}
	flags := clirun.NewFlagSet()
	parsed := func() bool { return clirun.Parse(flags, args[1:]) == nil }
	switch args[0] {
	case "history":
		person := flags.Int64("person", 0, "")
		limit := flags.Int("limit", 20, "")
		flags.Bool("json", false, "")
		return flags, parsed() && flags.NArg() == 0 && (!flags.Changed("person") || *person > 0) && *limit >= 1 && *limit <= 200
	case "status":
		flags.Int("limit", 0, "")
		flags.Bool("json", false, "")
		return flags, parsed() && flags.NArg() == 0
	case "profiles":
		flags.Bool("json", false, "")
		return flags, parsed() && flags.NArg() == 0
	case "consent":
		flags.Bool("json", false, "")
		return flags, parsed() && flags.NArg() == 1 && isLowerSHA256(flags.Arg(0))
	case "revoke":
		flags.Bool("all", false, "")
		flags.Bool("json", false, "")
		return flags, parsed() && flags.NArg() <= 1 && (flags.NArg() == 0 || isLowerSHA256(flags.Arg(0)))
	case "run":
		person := flags.Int64("person", 0, "")
		provider := flags.String("provider", "", "")
		idempotencyKey := flags.String("idempotency-key", "", "")
		flags.Bool("json", false, "")
		return flags, parsed() && flags.NArg() == 0 && *person > 0 &&
			cliRunSafeToken(*provider) && cliRunSafeToken(*idempotencyKey)
	case "suppress":
		person := flags.Int64("person", 0, "")
		namespace := flags.String("provider-namespace", "", "")
		class := flags.String("identifier-class", "", "")
		version := flags.String("normalization-version", "", "")
		keyID := flags.String("key-id", "", "")
		digest := flags.String("digest", "", "")
		reason := flags.String("reason", "", "")
		actor := flags.String("actor", "", "")
		if !parsed() || flags.NArg() != 0 {
			return nil, false
		}
		validReason := *reason == "opt_out" || *reason == "data_subject_request"
		if flags.Changed("person") {
			return flags, *person > 0 && *namespace == "" && *class == "" && *version == "" &&
				*keyID == "" && *digest == "" && *actor == "" && validReason
		}
		kind, fingerprint, found := strings.Cut(*namespace, ":")
		versionByClass := map[string]string{
			"email": "email-v1", "phone": "phone-v1", "public_profile_url": "public-url-v1",
			"provider_person_id": "provider-person-id-v1", "name_company": "name-company-v1",
		}
		wantVersion, validClass := versionByClass[*class]
		return flags, found && (kind == "exa" || kind == "sixtyfour") && isLowerSHA256(fingerprint) &&
			validClass && *version == wantVersion &&
			isLowerSHA256(*keyID) && isLowerSHA256(*digest) && validReason && *actor == "cli"
	default:
		return nil, false
	}
}

func cliRunSafeToken(value string) bool {
	if len(value) == 0 || len(value) > 128 {
		return false
	}
	for _, char := range value {
		if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') || strings.ContainsRune("._:-", char) {
			continue
		}
		return false
	}
	return true
}

func isLowerSHA256(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	for _, char := range value {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

// newCLINDJSONEventWriter streams events as NDJSON. Write deadlines are
// handled once per request by timeoutMiddleware, which clears the server's
// absolute WriteTimeout for long daemon requests; every NDJSON route is in
// isLongDaemonRequest, so the writer itself never touches deadlines.
func newCLINDJSONEventWriter[T any](w http.ResponseWriter) func(T) error {
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	enc := jsontext.NewEncoder(w, jsontext.AllowInvalidUTF8(true))
	flusher, _ := w.(http.Flusher)
	return func(event T) error {
		if err := json.MarshalEncode(enc, event, json.Deterministic(true)); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}
}

// cliRunEnvAllowed permits the static forwarding allowlist plus configured
// provider variables used by non-check commands. Provider checks use the
// separate fingerprint-bound policy in cliRunSavedProviderCheckEnvAllowed.
func (s *Server) cliRunEnvAllowed(name string) bool {
	if clirun.EnvAllowed(name) {
		return true
	}
	if s.cfg == nil {
		return false
	}
	for _, keyEnv := range []string{
		s.cfg.Vector.Embeddings.APIKeyEnv,
		s.configuredPeopleProviderKeyEnv(),
		s.cfg.People.Enrichment.SuppressionKeyEnv,
	} {
		if keyEnv != "" && name == keyEnv {
			return true
		}
	}
	for _, provider := range s.cfg.People.Enrichment.Providers {
		if provider.APIKeyEnv != "" && name == provider.APIKeyEnv {
			return true
		}
	}
	return false
}

func (s *Server) configuredPeopleProviderKeyEnv() string {
	sweep, ok := s.currentPeopleSweepConfig()
	if !ok {
		return ""
	}
	_, provider, err := sweep.ActiveProviderConfig()
	if err != nil || provider.Credential != peoplesweep.CredentialEnv {
		return ""
	}
	return provider.CredentialEnv
}

func (s *Server) currentPeopleSweepConfig() (peoplesweep.Config, bool) {
	if s.cfg == nil {
		return peoplesweep.Config{}, false
	}
	snapshot, err := config.ReadConfigFile(s.cfg.ConfigFilePath())
	if err != nil {
		return peoplesweep.Config{}, false
	}
	if !snapshot.Exists {
		return s.cfg.People.Sweep, true
	}
	loaded, err := config.LoadClientConfigFile(snapshot, s.cfg.HomeDir)
	if err != nil {
		return peoplesweep.Config{}, false
	}
	return loaded.People.Sweep, true
}

func (s *Server) cliDedupDeleteStore() (CLIDedupDeleteStore, *apiwire.HTTPError) {
	if s.store == nil {
		return nil, cliDedupStoreUnavailableError()
	}
	dedupStore, ok := s.store.(CLIDedupDeleteStore)
	if !ok {
		return nil, cliDedupStoreUnavailableError()
	}
	return dedupStore, nil
}

func (s *Server) planCLIDeleteDeduped(
	ctx context.Context,
	req cliDeleteDedupedPlanRequest,
) (cliDeleteDedupedPlanResponse, error) {
	dedupStore, apiErr := s.cliDedupDeleteStore()
	if apiErr != nil {
		return cliDeleteDedupedPlanResponse{}, apiErr
	}
	dedupStore = bindCLIDedupDeleteStoreContext(ctx, dedupStore)

	result, err := planCLIDeleteDedupedWith(dedupStore, req.scope())
	if err != nil {
		return cliDeleteDedupedPlanResponse{}, s.cliDedupDeleteError(err)
	}
	return result, nil
}

func (s *Server) executeCLIDeleteDeduped(
	ctx context.Context,
	req cliDeleteDedupedExecuteRequest,
) (cliDeleteDedupedExecuteResponse, error) {
	dedupStore, apiErr := s.cliDedupDeleteStore()
	if apiErr != nil {
		return cliDeleteDedupedExecuteResponse{}, apiErr
	}
	dedupStore = bindCLIDedupDeleteStoreContext(ctx, dedupStore)

	plan, err := planCLIDeleteDedupedWith(dedupStore, req.scope())
	if err != nil {
		return cliDeleteDedupedExecuteResponse{}, s.cliDedupDeleteError(err)
	}
	if err := validateCLIDeleteDedupedExpectations(req); err != nil {
		return cliDeleteDedupedExecuteResponse{}, s.cliDedupDeleteError(err)
	}
	if *req.ExpectedTotal != plan.Total {
		return cliDeleteDedupedExecuteResponse{}, apiwire.NewHTTPError(
			http.StatusConflict,
			"dedup_delete_plan_changed",
			"Dedup deletion plan changed; rerun delete-deduped",
		)
	}
	if *req.ExpectedBatchCount != plan.BatchCount {
		return cliDeleteDedupedExecuteResponse{}, apiwire.NewHTTPError(
			http.StatusConflict,
			"dedup_delete_plan_changed",
			"Dedup deletion plan changed; rerun delete-deduped",
		)
	}
	if !req.AllHidden {
		if !dedupExpectedBatchesMatch(req.ExpectedBatches, plan.Batches) {
			return cliDeleteDedupedExecuteResponse{}, dedupDeletePlanChangedError()
		}
	}
	if plan.Total == 0 {
		return cliDeleteDedupedExecuteResponse{BatchCount: plan.BatchCount}, nil
	}

	var backupPath string
	if !req.NoBackup {
		backupPath, err = s.deleteDedupedBackupPath()
		if err != nil {
			return cliDeleteDedupedExecuteResponse{}, apiwire.NewHTTPError(
				http.StatusInternalServerError,
				"dedup_backup_failed",
				fmt.Sprintf("Backup database failed: %v", err),
			)
		}
		if err := dedupStore.BackupDatabase(backupPath); err != nil {
			return cliDeleteDedupedExecuteResponse{}, apiwire.NewHTTPError(
				http.StatusInternalServerError,
				"dedup_backup_failed",
				fmt.Sprintf("Backup database failed: %v", err),
			)
		}
	}

	var deletedTotal int64
	var batchCount int64
	if req.AllHidden {
		deleted, distinct, err := dedupStore.DeleteAllDeduped()
		if err != nil {
			return cliDeleteDedupedExecuteResponse{}, fmt.Errorf("delete all dedup-hidden: %w", err)
		}
		deletedTotal = deleted
		batchCount = distinct
	} else {
		batchCount = int64(len(req.BatchIDs))
		deletedTotal, err = dedupStore.DeleteDedupedBatches(req.BatchIDs)
		if err != nil {
			return cliDeleteDedupedExecuteResponse{}, fmt.Errorf("delete selected dedup batches: %w", err)
		}
	}

	return cliDeleteDedupedExecuteResponse{
		Deleted:    deletedTotal,
		BatchCount: batchCount,
		BackupPath: backupPath,
	}, nil
}

func planCLIDeleteDedupedWith(
	dedupStore CLIDedupDeleteStore,
	req cliDeleteDedupedScopeRequest,
) (cliDeleteDedupedPlanResponse, error) {
	if err := validateCLIDeleteDedupedScope(req); err != nil {
		return cliDeleteDedupedPlanResponse{}, err
	}

	if req.AllHidden {
		total, distinct, err := dedupStore.CountAllDeduped()
		if err != nil {
			return cliDeleteDedupedPlanResponse{}, err
		}
		return cliDeleteDedupedPlanResponse{
			Total:      total,
			BatchCount: distinct,
		}, nil
	}

	stats, total, err := dedupStore.CountDedupedBatches(req.BatchIDs)
	if err != nil {
		return cliDeleteDedupedPlanResponse{}, err
	}
	return cliDeleteDedupedPlanResponse{
		Total:      total,
		BatchCount: int64(len(req.BatchIDs)),
		Batches:    dedupBatchResponses(stats),
	}, nil
}

func validateCLIDeleteDedupedScope(req cliDeleteDedupedScopeRequest) error {
	switch {
	case req.AllHidden && len(req.BatchIDs) > 0:
		return newCLIRequestError("--batch and --all-hidden are mutually exclusive")
	case req.AllHidden:
		return nil
	case len(req.BatchIDs) == 0:
		return newCLIRequestError("must specify --batch or --all-hidden")
	}
	for _, id := range req.BatchIDs {
		if strings.TrimSpace(id) == "" {
			return newCLIRequestError("batch id cannot be empty")
		}
	}
	return nil
}

func validateCLIDeleteDedupedExpectations(req cliDeleteDedupedExecuteRequest) error {
	switch {
	case req.ExpectedTotal == nil:
		return newCLIRequestError("expected_total is required for delete execution")
	case req.ExpectedBatchCount == nil:
		return newCLIRequestError("expected_batch_count is required for delete execution")
	case req.ExpectedBatches == nil:
		return newCLIRequestError("expected_batches is required for delete execution")
	case req.AllHidden && len(req.ExpectedBatches) > 0:
		return newCLIRequestError("expected_batches cannot be used with --all-hidden")
	}
	return nil
}

func dedupExpectedBatchesMatch(
	expected []cliDeleteDedupedBatchResponse,
	actual []cliDeleteDedupedBatchResponse,
) bool {
	if len(expected) != len(actual) {
		return false
	}
	for i := range expected {
		if expected[i].ID != actual[i].ID || expected[i].Count != actual[i].Count {
			return false
		}
	}
	return true
}

func dedupDeletePlanChangedError() *apiwire.HTTPError {
	return apiwire.NewHTTPError(
		http.StatusConflict,
		"dedup_delete_plan_changed",
		"Dedup deletion plan changed; rerun delete-deduped",
	)
}

func dedupBatchResponses(stats []store.DedupedBatchCount) []cliDeleteDedupedBatchResponse {
	out := make([]cliDeleteDedupedBatchResponse, 0, len(stats))
	for _, stat := range stats {
		out = append(out, cliDeleteDedupedBatchResponse{
			ID:    stat.ID,
			Count: stat.Count,
		})
	}
	return out
}

func (s *Server) deleteDedupedBackupPath() (string, error) {
	if s.cfg == nil {
		return "", errors.New("config unavailable")
	}
	dbFilePath, err := s.cfg.DatabasePath()
	if err != nil {
		return "", fmt.Errorf("resolve database path: %w", err)
	}
	return filepath.Join(
		filepath.Dir(dbFilePath),
		filepath.Base(dbFilePath)+".delete-deduped-backup-"+time.Now().Format("20060102-150405"),
	), nil
}

func (s *Server) cliDedupDeleteError(err error) *apiwire.HTTPError {
	if err == nil {
		return nil
	}
	if requestErr, ok := errors.AsType[*cliRequestError](err); ok {
		return apiwire.NewHTTPError(http.StatusBadRequest, requestErr.code, requestErr.message)
	}
	s.logger.Error("failed CLI dedup delete operation", "error", err)
	return apiwire.NewHTTPError(http.StatusInternalServerError, "internal_error", "Dedup delete operation failed")
}

func (s *Server) handleCLISearch(w http.ResponseWriter, r *http.Request) {
	if s.store == nil || s.queryEngineForContext(r.Context()) == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "store_unavailable", "Database not available")
		return
	}
	cliStore, apiErr := s.cliStore()
	if apiErr != nil {
		apiwire.WriteHTTPError(w, apiErr)
		return
	}
	cliStore = bindCLIStoreContext(r.Context(), cliStore)

	engine := s.queryEngineForContext(r.Context())
	grouped, ok := conversationSearch[query.CompositeConversationSearcher](w, r, engine)
	if !ok {
		return
	}
	account := r.URL.Query().Get("account")
	collection := r.URL.Query().Get("collection")

	includeSnippet := false
	if r.URL.Query().Has("include_snippet") {
		var err error
		includeSnippet, err = strconv.ParseBool(r.URL.Query().Get("include_snippet"))
		if err != nil {
			apiwire.WriteError(w, http.StatusBadRequest, "invalid_include_snippet", "include_snippet must be a boolean")
			return
		}
	}

	limit := parseCLISearchInt(r.URL.Query().Get("limit"), 50)
	if limit <= 0 {
		limit = 50
	}
	if limit > remoteSearchLimit && s.remoteClientRequest(r) {
		apiwire.WriteError(w, http.StatusBadRequest, "remote_search_limit", fmt.Sprintf("Remote client search limit must not exceed %d", remoteSearchLimit))
		return
	}
	offset := max(parseCLISearchInt(r.URL.Query().Get("offset"), 0), 0)

	queryStr := r.URL.Query().Get("q")
	parsed := search.ParseOR(queryStr)
	if err := parsed.Err(); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_query", err.Error())
		return
	}
	deletionScope, err := search.ParseDeletionScope(r.URL.Query().Get("deletion_scope"))
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_deletion_scope", err.Error())
		return
	}
	parsed.DeletionScope = deletionScope
	switch r.URL.Query().Get("sort") {
	case "", "date":
	case "relevance":
		parsed.SortRelevance = true
	default:
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_sort", "Use date or relevance for sort.")
		return
	}
	for _, raw := range r.URL.Query()["message_type"] {
		for typ := range strings.SplitSeq(raw, ",") {
			typ = strings.TrimSpace(strings.ToLower(typ))
			if typ != "" {
				parsed.MessageTypes = append(parsed.MessageTypes, typ)
			}
		}
	}

	var scope cliScope
	admitted, scoped := r.Context().Value(agentReadScopeKey{}).(agentReadScope)
	if scoped {
		scope = admitted.scope
		if scope.Collection != nil {
			collection = scope.Collection.Name
		}
	} else if account != "" || collection != "" || r.URL.Query().Has("source_id") {
		scope, err = resolveCLIReadScope(r, cliStore, account, collection)
		if err != nil {
			apiwire.WriteHTTPError(w, s.cliScopeError(err))
			return
		}
	}
	if scope.Account.Input != "" {
		if len(scope.sourceIDs()) == 0 {
			apiwire.WriteError(w, http.StatusBadRequest, "empty_scope", cliEmptyScopeMessage(scope.Account.Input, collection))
			return
		}
		parsed.AccountIDs = append(parsed.AccountIDs, scope.sourceIDs()...)
	}
	if parsed.IsEmpty() {
		apiwire.WriteError(w, http.StatusBadRequest, "empty_search", "empty search query")
		return
	}
	if scoped {
		parsed.AccountIDs = admitted.ids
	}
	resp := cliSearchResponse{
		ScopeLabel:       scope.displayName(),
		ScopeSourceCount: len(scope.sourceIDs()),
	}

	if scoped {
		resp.ScopeSourceCount = admitted.sourceCount()
		if admitted.scope.Account.Input == "" {
			resp.ScopeLabel = s.agentReadScopeLabel(r)
		}
	}
	resp.IndexState = admitted.indexState
	if !scoped {
		resp.IndexState = s.ensureCLISearchIndexAsync(cliStore, true)
	}
	var results []query.MessageSummary
	var hits []query.ConversationHit
	var releaseSnapshot func()
	if grouped != nil {
		// Keep the selected representatives and their excerpts in one snapshot.
		if snapshots, ok := s.store.(agentReadSnapshotStore); ok && !scoped {
			ctx, release, err := snapshots.BeginReadSnapshotContext(r.Context())
			if err != nil {
				apiwire.WriteError(w, http.StatusInternalServerError, "search_failed", err.Error())
				return
			}
			defer release()
			releaseSnapshot = release
			r = r.WithContext(ctx)
		}
		var result *query.SearchFastResult
		result, err = grouped.SearchConversations(r.Context(), parsed, limit, offset)
		if err == nil {
			hits, resp.HasMore = result.Conversations, result.HasMore
			results = representatives(hits)
		}
	} else {
		results, err = engine.Search(r.Context(), parsed, limit+1, offset)
	}
	if err != nil {
		if s.writeIfSearchUnavailable(w, err) {
			return
		}
		s.logger.Error("CLI search failed", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "search_failed", err.Error())
		return
	}
	if len(results) > limit {
		resp.HasMore = true
		results = results[:limit]
	}
	if includeSnippet || grouped != nil {
		metadata, err := s.searchMetadata(r.Context(), resultIDs(results), parsed, true)
		if err != nil {
			apiwire.WriteError(w, http.StatusInternalServerError, "search_failed", err.Error())
			return
		}
		for i := range results {
			if item, ok := metadata[results[i].ID]; ok {
				results[i].AttachmentNames = item.AttachmentNames
				results[i].MatchSnippet = item.MatchSnippet
			}
		}
	}
	if !s.maskSearchResults(w, r, results, hits) {
		return
	}
	if releaseSnapshot != nil {
		releaseSnapshot()
		r = r.WithContext(store.WithoutReadSnapshotContext(r.Context()))
	}
	resp.Results = results
	if grouped != nil {
		resp.Conversations = conversationHits(hits, results)
		resp.Results = []query.MessageSummary{}
	}
	if !scoped && len(results) == 0 && offset == 0 && len(parsed.TextTerms) > 0 &&
		len(parsed.AccountAddrs) == 0 && len(parsed.ReceivedAddrs) == 0 &&
		parsed.DeletionScope != search.DeletionScopeDeleted && parsed.DeletionScope != search.DeletionScopeAny {
		resp.HybridAvailable = s.hybridHintAvailable(r.Context(), parsed.MessageTypes)
	}
	apiwire.WriteJSON(w, http.StatusOK, resp)
}

// ensureCLISearchIndexAsync makes sure exactly one background worker is
// verifying (and if needed, repopulating) the FTS index, and reports what
// that worker is currently doing so the response can carry it. Searches
// never wait on this work: the completeness probe alone scans every message
// — a minute on a large archive — and it used to run inline on the first
// search of every daemon process, which reads as a hung CLI. A failed
// backfill clears the running flag so an owner search retries; agents retain
// uncertainty until owner verification, rebuild or restart.
func (s *Server) ensureCLISearchIndexAsync(cliStore CLIStore, mayRepair bool) string {
	s.ftsEnsureMu.Lock()
	defer s.ftsEnsureMu.Unlock()
	if s.ftsIndexComplete.Load() {
		return ""
	}
	state, _ := s.ftsIndexState.Load().(string)
	if s.ftsEnsureRunning.Load() {
		if mayRepair {
			s.ftsEnsureMayRepair = true
		}
		return state
	}
	if !mayRepair && (state == cliSearchIndexStateUnverified || state == cliSearchIndexStateAwaitingOwner) {
		return state
	}
	knownIncomplete := state == cliSearchIndexStateAwaitingOwner
	needsQuick := false
	if mayRepair && !knownIncomplete {
		s.ftsEnsureMu.Unlock()
		needsQuick = cliStore.NeedsFTSBackfillQuick()
		s.ftsEnsureMu.Lock()
		if s.ftsIndexComplete.Load() {
			return ""
		}
		state, _ = s.ftsIndexState.Load().(string)
		if s.ftsEnsureRunning.Load() {
			s.ftsEnsureMayRepair = true
			return state
		}
		knownIncomplete = state == cliSearchIndexStateAwaitingOwner
	}
	failed := state == cliSearchIndexStateUnverified
	state = cliSearchIndexStateChecking
	if mayRepair && (knownIncomplete || needsQuick) {
		state = cliSearchIndexStateBuilding
	} else if failed {
		state = cliSearchIndexStateUnverified
	}
	if bound, ok := cliStore.(*requestCLIStore); ok {
		cliStore = bound.CLIStore
	}
	s.importMu.Lock()
	if s.importsClosed {
		s.importMu.Unlock()
		return state
	}
	finishIdle, ok := s.idleTracker.BeginMaintenanceWorkContext(s.importContext)
	if !ok {
		s.importMu.Unlock()
		return state
	}
	s.importWG.Add(1)
	s.importMu.Unlock()
	s.ftsEnsureMayRepair = mayRepair
	s.ftsEnsureRunning.Store(true)
	s.ftsIndexState.Store(state)
	go func() {
		defer s.importWG.Done()
		defer finishIdle()
		s.runCLISearchIndexEnsure(cliStore, knownIncomplete, !mayRepair)
	}()
	return state
}

func (s *Server) runCLISearchIndexEnsure(cliStore CLIStore, knownIncomplete, bounded bool) {
	rebuildGen := s.ftsRebuildGen.Load()
	state := ""
	complete := false
	published := false
	defer func() {
		if published {
			return
		}
		s.ftsEnsureMu.Lock()
		defer s.ftsEnsureMu.Unlock()
		if rebuildGen%2 == 0 && rebuildGen == s.ftsRebuildGen.Load() {
			if complete {
				s.ftsIndexComplete.Store(true)
			}
			s.ftsIndexState.Store(state)
		}
		s.ftsEnsureRunning.Store(false)
	}()
	needs := knownIncomplete
	for !knownIncomplete {
		var err error
		needs, err = s.probeFTSBackfillNeeded(cliStore, bounded)
		if err == nil {
			break
		}
		s.ftsEnsureMu.Lock()
		if bounded && s.ftsEnsureMayRepair && s.importContext.Err() == nil {
			s.ftsEnsureMu.Unlock()
			bounded = false
			continue
		}
		if rebuildGen%2 == 0 && rebuildGen == s.ftsRebuildGen.Load() {
			state = cliSearchIndexStateUnverified
			s.ftsIndexState.Store(state)
		}
		s.ftsEnsureRunning.Store(false)
		published = true
		s.ftsEnsureMu.Unlock()
		return
	}
	if !needs {
		complete = true
		return
	}
	state = cliSearchIndexStateAwaitingOwner
	s.ftsEnsureMu.Lock()
	if !s.ftsEnsureMayRepair {
		if rebuildGen%2 == 0 && rebuildGen == s.ftsRebuildGen.Load() {
			s.ftsIndexState.Store(state)
		}
		s.ftsEnsureRunning.Store(false)
		published = true
		s.ftsEnsureMu.Unlock()
		return
	}
	s.ftsIndexState.Store(cliSearchIndexStateBuilding)
	s.ftsEnsureMu.Unlock()
	done, ok := s.beginBackgroundOperationGateWork(s.importContext, "a search index build")
	if !ok {
		return
	}
	defer done()
	if needed, err := s.probeFTSBackfillNeeded(cliStore, false); err != nil {
		s.logger.Error("failed to verify CLI search index", "error", err)
		return
	} else if !needed {
		state = ""
		rebuildGen = s.ftsRebuildGen.Load()
		complete = true
		return
	}
	if _, err := s.backfillFTSWithActivity(bindCLIStoreContext(s.importContext, cliStore)); err != nil {
		s.logger.Error("failed to build CLI search index", "error", err)
		return
	}
	// Repair ran under the rebuild gate, so its final index supersedes earlier observations.
	state = ""
	rebuildGen = s.ftsRebuildGen.Load()
	complete = true
}

func (s *Server) probeFTSBackfillNeeded(cliStore CLIStore, bounded bool) (bool, error) {
	ctx := s.importContext
	if bounded {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, QueryEndpointTimeout)
		defer cancel()
	}
	end := s.beginActivity("checking the search index")
	defer end()
	started := time.Now()
	if bounded && bindCLIStoreContext(ctx, cliStore).NeedsFTSBackfillQuick() {
		s.ftsEnsureMu.Lock()
		state := cliSearchIndexStateAwaitingOwner
		if s.ftsEnsureMayRepair {
			state = cliSearchIndexStateBuilding
		}
		s.ftsIndexState.Store(state)
		s.ftsEnsureMu.Unlock()
	}
	var needs bool
	var err error
	if st, ok := cliStore.(ContextCLIStore); ok {
		needs, err = st.NeedsFTSBackfillContext(ctx)
	} else {
		needs = cliStore.NeedsFTSBackfill()
		err = ctx.Err()
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		s.logger.Info("search index completeness probe finished", "needs_backfill", needs, "duration", elapsed.Round(time.Millisecond).String())
	}
	return needs, err
}

// backfillFTSWithActivity runs the FTS backfill with its progress mirrored
// into the activity label, so authenticated /health reports live counts
// instead of the gate's static "a search index build".
func (s *Server) backfillFTSWithActivity(cliStore CLIStore) (int64, error) {
	end := s.beginActivity("building the search index")
	defer end()
	started := time.Now()
	s.logger.Info("building CLI search index")
	n, err := cliStore.BackfillFTS(func(done, total int64) {
		s.setActivityLabel(fmt.Sprintf(
			"building the search index (%d/%d messages)", done, total))
	})
	if err != nil {
		return n, err
	}
	s.logger.Info("built CLI search index",
		"indexed", n,
		"duration", time.Since(started).Round(time.Millisecond).String(),
	)
	return n, nil
}

func (s *Server) handleCLIRebuildFTS(w http.ResponseWriter, r *http.Request) {
	cliStore, apiErr := s.cliStore()
	if apiErr != nil {
		apiwire.WriteHTTPError(w, apiErr)
		return
	}
	cliStore = bindCLIStoreContext(r.Context(), cliStore)

	writeEvent := newCLINDJSONEventWriter[cliRebuildFTSEvent](w)

	// A rebuild clears and repopulates the FTS index in batches. Invalidate
	// the memoized completeness flag before starting so any concurrent CLI
	// search re-probes (and serializes behind this POST via the operation
	// gate) instead of trusting a stale "complete" cache while the index is
	// mid-rebuild or left incomplete by a failed rebuild. Only a successful
	// rebuild re-sets the flag.
	//
	// The generation is seqlock-style: odd while this handler runs, bumped
	// back to even on return. The ensure worker's ungated probe can overlap
	// a rebuild in either direction — it may start before this bump and
	// finish after (generation moved), or start after the bump while its
	// read snapshot still predates the index clear (generation odd). It
	// only memoizes a "complete" observation on an even, unchanged
	// generation, so both interleavings discard the stale result.
	s.ftsRebuildGen.Add(1)
	defer s.ftsRebuildGen.Add(1)
	s.ftsIndexComplete.Store(false)
	s.ftsIndexState.Store("")

	var writeErr error
	indexed, err := cliStore.RebuildFTS(func(done, total int64) {
		if writeErr != nil {
			return
		}
		writeErr = writeEvent(cliRebuildFTSEvent{
			Type:  "progress",
			Done:  done,
			Total: total,
		})
	})
	if err != nil {
		s.logger.Error("failed to rebuild CLI FTS index", "error", err)
		if writeErr == nil {
			writeErr = writeEvent(cliRebuildFTSEvent{
				Type:  "error",
				Error: err.Error(),
			})
		}
		return
	}
	// The rebuild fully repopulated the index; safe to re-memoize so later CLI
	// searches skip the expensive backfill probe again.
	s.ftsIndexComplete.Store(true)
	s.ftsIndexState.Store("")
	if writeErr == nil {
		writeErr = writeEvent(cliRebuildFTSEvent{
			Type:    "complete",
			Indexed: indexed,
		})
	}
	if writeErr != nil {
		s.logger.Error("failed to stream CLI FTS rebuild event", "error", writeErr)
	}
}

func (s *Server) handleCLIAccounts(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "store_unavailable", "Database not available")
		return
	}
	cliStore, apiErr := s.cliStore()
	if apiErr != nil {
		apiwire.WriteHTTPError(w, apiErr)
		return
	}
	cliStore = bindCLIStoreContext(r.Context(), cliStore)

	sources, err := cliStore.ListSources("")
	if err != nil {
		s.logger.Error("failed to list CLI accounts", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to list accounts")
		return
	}

	if s.requestAuthentication(r).Grant != nil {
		sources = slices.DeleteFunc(sources, func(src *store.Source) bool { return !slices.Contains(agentReadSourceIDs(r), src.ID) })
	}
	counts, err := cliStore.SourceMessageCountsContext(r.Context())
	if err != nil {
		if apiwire.WriteIfContextError(w, err) {
			return
		}
		s.logger.Error("failed to count CLI account messages", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to list accounts")
		return
	}
	accounts := make([]cliAccountResponse, 0, len(sources))
	for _, src := range sources {
		accounts = append(accounts, newCLIAccountResponse(src, counts[src.ID].Live, counts[src.ID].SourceDeleted))
	}

	var response cliAccountsResponse
	if lister, ok := s.store.(virtualAccountLister); ok {
		var virtual map[int64][]store.VirtualAccount
		var stale bool
		var err error
		if s.sourceScopedRead(r) {
			// Scoped readers use their authorization snapshot:
			// the shared cache may predate a source whose ID was reused.
			virtual, err = lister.ListVirtualAccountsContext(r.Context())
		} else {
			virtual, _, stale, err = s.virtualAccountSnapshots.GetVersion(
				r.Context(), s.importContext, "", s.virtualAccountCatalogVersion(r.Context(), lister),
				s.statsSnapshotWait, r.Header.Get(apiprotocol.AllowPendingCountsHeader) == "true",
				lister.ListVirtualAccountsContext,
			)
		}
		// The catalog is extra detail; a slow or failed read still returns
		// the accounts with whatever children the last snapshot held.
		if err != nil && apiwire.WriteIfContextError(w, r.Context().Err()) {
			return
		}
		if err != nil {
			s.logger.Warn("listing accounts without virtual accounts", "error", err)
		}
		response.VirtualAccountsUnavailable = stale || err != nil
		for i := range accounts {
			accounts[i].VirtualAccounts = virtual[accounts[i].ID]
		}
	}

	if s.sourceScopedRead(r) {
		// A merge target outside the authorized sources stays hidden.
		for i := range accounts {
			if !slices.ContainsFunc(sources, func(src *store.Source) bool { return src.ID == accounts[i].MergedIntoSourceID }) {
				accounts[i].MergedIntoSourceID = 0
			}
		}
	}
	response.Accounts = accounts
	apiwire.WriteJSON(w, http.StatusOK, response)
}

func newCLIAccountResponse(src *store.Source, count, sourceDeleted int64) cliAccountResponse {
	account := cliAccountResponse{
		Identifier: src.Identifier, Alias: src.Alias, HistoryOnly: src.HistoryOnly,
		Retired:          src.MergedIntoSourceID != 0,
		ReanchorRequired: src.ReanchorRequired, MergedIntoSourceID: src.MergedIntoSourceID,
		ID:                 src.ID,
		Email:              src.Identifier,
		Type:               src.SourceType,
		MessageCount:       count,
		SourceDeletedCount: sourceDeleted,
	}
	if src.SourceType == "imap" && src.SyncConfig.Valid {
		if cfg, err := imapclient.ConfigFromJSON(src.SyncConfig.String); err == nil {
			account.AuthMethod = string(cfg.EffectiveAuthMethod())
		}
	}
	if src.DisplayName.Valid {
		account.DisplayName = src.DisplayName.String
	}
	if src.OAuthApp.Valid {
		account.OAuthApp = src.OAuthApp.String
	}
	if src.LastSyncAt.Valid {
		lastSync := src.LastSyncAt.Time.UTC()
		account.LastSync = &lastSync
	}
	return account
}

func (s *Server) updateCLIAccount(
	ctx context.Context,
	req accountops.UpdateRequest,
) (accountops.UpdateResult, error) {
	cliStore, apiErr := s.cliStore()
	if apiErr != nil {
		return accountops.UpdateResult{}, apiErr
	}
	cliStore = bindCLIStoreContext(ctx, cliStore)

	var result accountops.UpdateResult
	var err error
	if settings, ok := s.store.(accountops.SettingsStore); ok {
		result, err = accountops.UpdateAccount(ctx, settings, req)
	} else {
		result, err = accountops.UpdateDisplayName(ctx, cliStore, req)
	}
	if err != nil {
		return accountops.UpdateResult{}, s.operationError(
			err,
			accountOperationErrorPolicy,
			"Failed to update account",
		)
	}
	if req.HistoryOnly != nil || req.AcceptReanchor {
		s.pokeSyncAlerts()
	}
	return result, nil
}

func (s *Server) handleCLICollections(w http.ResponseWriter, r *http.Request) {
	cliStore, apiErr := s.cliStore()
	if apiErr != nil {
		apiwire.WriteHTTPError(w, apiErr)
		return
	}
	cliStore = bindCLIStoreContext(r.Context(), cliStore)

	collections, err := cliStore.ListCollections()
	if err != nil {
		s.logger.Error("failed to list CLI collections", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to list collections")
		return
	}

	resp := make([]cliCollectionResponse, 0, len(collections))
	for _, coll := range collections {
		if s.requestAuthentication(r).Grant != nil {
			if len(coll.SourceIDs) == 0 || slices.ContainsFunc(coll.SourceIDs, func(id int64) bool { return !slices.Contains(agentReadSourceIDs(r), id) }) {
				continue
			}
		}
		item, err := cliCollectionResponseFromStore(cliStore, coll)
		if err != nil {
			s.logger.Error("failed to hydrate CLI collection", "collection", coll.Name, "error", err)
			apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to list collections")
			return
		}
		resp = append(resp, item)
	}
	apiwire.WriteJSON(w, http.StatusOK, cliCollectionsResponse{Collections: resp})
}

func (s *Server) handleCLICollection(w http.ResponseWriter, r *http.Request) {
	cliStore, apiErr := s.cliStore()
	if apiErr != nil {
		apiwire.WriteHTTPError(w, apiErr)
		return
	}
	cliStore = bindCLIStoreContext(r.Context(), cliStore)
	name := r.URL.Query().Get("name")
	if name == "" {
		apiwire.WriteError(w, http.StatusBadRequest, "missing_name", "Collection name is required")
		return
	}
	coll, err := cliStore.GetCollectionByName(name)
	if err != nil {
		if errors.Is(err, store.ErrCollectionNotFound) {
			apiwire.WriteError(w, http.StatusNotFound, "not_found", "Collection not found")
			return
		}
		s.logger.Error("failed to get CLI collection", "name", name, "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve collection")
		return
	}
	item, err := cliCollectionResponseFromStore(cliStore, coll)
	if err != nil {
		s.logger.Error("failed to hydrate CLI collection", "collection", coll.Name, "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve collection")
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, cliCollectionEnvelope{Collection: item})
}

type cliCollectionMembersResponse struct {
	Name      string  `json:"name"`
	SourceIDs []int64 `json:"source_ids"`
}

func (s *Server) handleCLICollectionMembers(w http.ResponseWriter, r *http.Request) {
	cliStore, apiErr := s.cliStore()
	if apiErr != nil {
		apiwire.WriteHTTPError(w, apiErr)
		return
	}
	name := r.URL.Query().Get("name")
	if name == "" {
		apiwire.WriteError(w, http.StatusBadRequest, "missing_name", "Collection name is required")
		return
	}
	ids, err := bindCLIStoreContext(r.Context(), cliStore).GetCollectionSourceIDs(name)
	if errors.Is(err, store.ErrCollectionNotFound) {
		apiwire.WriteError(w, http.StatusNotFound, "not_found", "Collection not found")
		return
	}
	if err != nil {
		s.logger.Error("failed to get collection members", "name", name, "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve collection")
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, cliCollectionMembersResponse{Name: name, SourceIDs: ids})
}

func (s *Server) createCLICollection(
	ctx context.Context,
	req collectionops.CreateRequest,
) (collectionops.MutationResult, error) {
	cliStore, apiErr := s.cliStore()
	if apiErr != nil {
		return collectionops.MutationResult{}, apiErr
	}
	cliStore = bindCLIStoreContext(ctx, cliStore)
	result, err := collectionops.Create(ctx, cliStore, req)
	if err != nil {
		return collectionops.MutationResult{}, s.operationError(
			err,
			collectionOperationErrorPolicy,
			"Failed to create collection",
		)
	}
	return result, nil
}

func (s *Server) renameCLICollection(
	ctx context.Context,
	req collectionops.RenameRequest,
) (collectionops.MutationResult, error) {
	cliStore, apiErr := s.cliStore()
	if apiErr != nil {
		return collectionops.MutationResult{}, apiErr
	}
	result, err := collectionops.Rename(ctx, cliStore, req)
	if err != nil {
		return collectionops.MutationResult{}, s.operationError(
			err,
			collectionOperationErrorPolicy,
			"Failed to rename collection",
		)
	}
	return result, nil
}

func (s *Server) addCLICollectionSources(
	ctx context.Context,
	name string,
	req collectionops.SourcesRequest,
) (collectionops.MutationResult, error) {
	cliStore, apiErr := s.cliStore()
	if apiErr != nil {
		return collectionops.MutationResult{}, apiErr
	}
	cliStore = bindCLIStoreContext(ctx, cliStore)
	result, err := collectionops.AddSources(ctx, cliStore, name, req)
	if err != nil {
		return collectionops.MutationResult{}, s.operationError(
			err,
			collectionOperationErrorPolicy,
			"Failed to add collection sources",
		)
	}
	return result, nil
}

func (s *Server) removeCLICollectionSources(
	ctx context.Context,
	name string,
	req collectionops.SourcesRequest,
) (collectionops.MutationResult, error) {
	cliStore, apiErr := s.cliStore()
	if apiErr != nil {
		return collectionops.MutationResult{}, apiErr
	}
	cliStore = bindCLIStoreContext(ctx, cliStore)
	result, err := collectionops.RemoveSources(ctx, cliStore, name, req)
	if err != nil {
		return collectionops.MutationResult{}, s.operationError(
			err,
			collectionOperationErrorPolicy,
			"Failed to remove collection sources",
		)
	}
	return result, nil
}

func (s *Server) deleteCLICollection(
	ctx context.Context,
	name string,
) (collectionops.MutationResult, error) {
	cliStore, apiErr := s.cliStore()
	if apiErr != nil {
		return collectionops.MutationResult{}, apiErr
	}
	cliStore = bindCLIStoreContext(ctx, cliStore)
	result, err := collectionops.Delete(cliStore, name)
	if err != nil {
		return collectionops.MutationResult{}, s.operationError(
			err,
			collectionOperationErrorPolicy,
			"Failed to delete collection",
		)
	}
	return result, nil
}

func (s *Server) cliScopeError(err error) *apiwire.HTTPError {
	return s.operationError(err, scopeOperationErrorPolicy, "Failed to resolve CLI scope")
}

func (s *Server) getCLIIdentities(
	ctx context.Context,
	account string,
	collection string,
	sourceID int64,
	sourceIDSet bool,
	primaryOnly bool,
) (cliIdentitiesResponse, error) {
	if s.store == nil {
		return cliIdentitiesResponse{}, apiwire.NewHTTPError(
			http.StatusServiceUnavailable,
			"store_unavailable",
			"Database not available",
		)
	}
	cliStore, apiErr := s.cliStore()
	if apiErr != nil {
		return cliIdentitiesResponse{}, apiErr
	}
	cliStore = bindCLIStoreContext(ctx, cliStore)

	if sourceIDSet && sourceID <= 0 {
		return cliIdentitiesResponse{}, apiwire.NewHTTPError(
			http.StatusBadRequest,
			"invalid_scope",
			"source ID must be positive",
		)
	}
	if (account != "" && collection != "") ||
		(sourceIDSet && (account != "" || collection != "")) {
		return cliIdentitiesResponse{}, apiwire.NewHTTPError(
			http.StatusBadRequest,
			"invalid_scope",
			"account, collection, and source ID selectors are mutually exclusive",
		)
	}

	var sourceIDs []int64
	switch {
	case sourceIDSet:
		src, err := identityops.ResolveSource(ctx, cliStore, identityops.SourceSelector{SourceID: sourceID})
		if err != nil {
			return cliIdentitiesResponse{}, s.cliScopeError(err)
		}
		sourceIDs = []int64{src.ID}
	case primaryOnly:
		if account == "" || collection != "" {
			return cliIdentitiesResponse{}, apiwire.NewHTTPError(
				http.StatusBadRequest,
				"invalid_scope",
				"primary_only requires account scope",
			)
		}
		scope, err := resolveCLIAccountScope(ctx, cliStore, account)
		if err != nil {
			return cliIdentitiesResponse{}, s.cliScopeError(err)
		}
		if scope.Account.Source == nil {
			return cliIdentitiesResponse{}, apiwire.NewHTTPError(
				http.StatusBadRequest,
				"invalid_scope",
				fmt.Sprintf("no account found for %q", account),
			)
		}
		sourceIDs = []int64{scope.Account.Source.ID}
	case account != "" || collection != "":
		scope, err := resolveCLIStatsScope(ctx, cliStore, account, collection)
		if err != nil {
			return cliIdentitiesResponse{}, s.cliScopeError(err)
		}
		sourceIDs = scope.sourceIDs()
	default:
		sources, err := cliStore.ListSources("")
		if err != nil {
			s.logger.Error("failed to list CLI identity accounts", "error", err)
			return cliIdentitiesResponse{}, apiwire.NewHTTPError(
				http.StatusInternalServerError,
				"internal_error",
				"Failed to list identities",
			)
		}
		sourceIDs = make([]int64, 0, len(sources))
		for _, src := range sources {
			if src != nil {
				sourceIDs = append(sourceIDs, src.ID)
			}
		}
	}

	rows, err := collectCLIIdentityRows(cliStore, sourceIDs)
	if err != nil {
		s.logger.Error("failed to collect CLI identities", "error", err)
		return cliIdentitiesResponse{}, apiwire.NewHTTPError(
			http.StatusInternalServerError,
			"internal_error",
			"Failed to list identities",
		)
	}
	return cliIdentitiesResponse{Rows: rows}, nil
}

func (s *Server) addCLIIdentity(ctx context.Context, req identityops.AddRequest) (identityops.AddResult, error) {
	cliStore, apiErr := s.cliStore()
	if apiErr != nil {
		return identityops.AddResult{}, apiErr
	}
	cliStore = bindCLIStoreContext(ctx, cliStore)

	result, err := identityops.Add(ctx, cliStore, req)
	if err != nil {
		return identityops.AddResult{}, s.operationError(
			err,
			identityOperationErrorPolicy,
			"Failed to add identity",
		)
	}
	// Confirming a brand new (source_id, address) pair bumps the store's
	// account-identity revision and invalidates the is_from_me flag baked
	// into the message Parquet shards, which only a full cache rebuild
	// re-derives. A synchronous derived refresh would be wasted work here:
	// the revision bump makes the derived-only child refuse its
	// precondition and escalate to a full rebuild inside this request,
	// duplicating the background build scheduled below. Skip it, report
	// the cache stale, and let that single background build repair
	// everything. Non-mutating outcomes leave the revision untouched, so
	// the cheap synchronous derived refresh succeeds and is sufficient.
	if result.Outcome == identityops.AddOutcomeAdded {
		s.scheduleAccountIdentityCacheRebuild()
		result.CacheState = identityCacheStateStale
	} else {
		result.CacheState = s.refreshIdentityCacheState(ctx)
	}
	return result, nil
}

func (s *Server) importCLIIdentities(
	ctx context.Context,
	req identityops.ImportRequest,
) (identityops.ImportResult, error) {
	cliStore, apiErr := s.cliStore()
	if apiErr != nil {
		return identityops.ImportResult{}, apiErr
	}
	discoveryStore, ok := bindCLIStoreContext(ctx, cliStore).(identityops.DiscoveryStore)
	if !ok {
		return identityops.ImportResult{}, cliStoreUnavailableError()
	}

	result, err := identityops.Import(ctx, discoveryStore, req)
	if discoveryAddedIdentity(result.Applied) {
		s.scheduleAccountIdentityCacheRebuild()
	}
	if err != nil {
		return result, s.operationError(
			err,
			identityOperationErrorPolicy,
			"Failed to import identities",
		)
	}
	return result, nil
}

func (s *Server) handleCLIIdentityDiscover(w http.ResponseWriter, r *http.Request) {
	decoder := jsontext.NewDecoder(r.Body)
	var rawBody jsontext.Value
	if err := json.UnmarshalDecode(decoder, &rawBody); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
		return
	}
	if !apiwire.RequireSingleJSONValue(w, decoder, "invalid_request") {
		return
	}
	var req identityops.DiscoverRequest
	if err := json.Unmarshal(rawBody, &req); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
		return
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(rawBody, &fields); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
		return
	}
	if _, sourceIDSet := fields["source_id"]; sourceIDSet && req.SourceID <= 0 {
		apiwire.WriteHTTPError(w, s.operationError(
			opserr.Invalid(errors.New("source ID must be positive")),
			identityOperationErrorPolicy,
			"Failed to discover identities",
		))
		return
	}

	cliStore, apiErr := s.cliStore()
	if apiErr != nil {
		apiwire.WriteHTTPError(w, apiErr)
		return
	}
	discoveryStore, ok := bindCLIStoreContext(r.Context(), cliStore).(identityops.DiscoveryStore)
	if !ok {
		apiwire.WriteHTTPError(w, cliStoreUnavailableError())
		return
	}

	var externalEvidence []identityops.ExternalEvidence
	if req.Provider {
		source, resolveErr := identityops.ResolveSource(r.Context(), discoveryStore, req.SourceSelector)
		if resolveErr != nil {
			apiwire.WriteHTTPError(w, s.operationError(
				resolveErr,
				identityOperationErrorPolicy,
				"Failed to discover identities",
			))
			return
		}
		externalEvidence, resolveErr = s.discoverProviderIdentityEvidence(r.Context(), cliStore, source)
		if resolveErr != nil {
			if apiwire.WriteIfContextError(w, resolveErr) {
				return
			}
			apiwire.WriteHTTPError(w, s.operationError(
				resolveErr, identityOperationErrorPolicy, "Failed to discover identities",
			))
			return
		}
		req.SourceSelector = identityops.SourceSelector{SourceID: source.ID}
	}

	streamStarted := false
	writeEvent := newCLINDJSONEventWriter[identityops.DiscoverEvent](w)
	result, err := identityops.DiscoverWithExternalEvidence(r.Context(), discoveryStore, req, externalEvidence, func(progress identityops.DiscoverProgress) error {
		streamStarted = true
		return writeEvent(identityops.DiscoverEvent{Type: "progress", Progress: &progress})
	})
	if discoveryAddedIdentity(result.Applied) {
		s.scheduleAccountIdentityCacheRebuild()
	}
	if err != nil {
		if !streamStarted {
			if apiwire.WriteIfContextError(w, err) {
				return
			}
			apiwire.WriteHTTPError(w, s.operationError(
				err,
				identityOperationErrorPolicy,
				"Failed to discover identities",
			))
			return
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || r.Context().Err() != nil {
			return
		}
		terminalError := identityDiscoveryTerminalError(err)
		s.logger.Info("CLI identity discovery stopped before completion", "error_code", terminalError.Code)
		if writeErr := writeEvent(identityops.DiscoverEvent{Type: "error", Error: &terminalError}); writeErr != nil {
			s.logger.Error("failed to stream CLI identity discovery error event", "error", writeErr)
		}
		return
	}
	if err := r.Context().Err(); err != nil {
		s.logger.Info("CLI identity discovery canceled before result", "error", err)
		return
	}
	if err := writeEvent(identityops.DiscoverEvent{Type: "result", Result: &result}); err != nil {
		s.logger.Error("failed to stream CLI identity discovery result", "error", err)
	}
}

// discoverProviderIdentityEvidence reads evidence from the selected source's provider.
func (s *Server) discoverProviderIdentityEvidence(
	ctx context.Context, cliStore CLIStore, source *store.Source,
) ([]identityops.ExternalEvidence, error) {
	if source.SourceType == "gmail" {
		if s.gmailProfileAddress == nil {
			return nil, opserr.Invalid(errors.New(
				"authenticated Gmail profile discovery is unavailable on this daemon",
			))
		}
		address, err := s.gmailProfileAddress(ctx, source)
		if err != nil {
			if credentialErr, ok := errors.AsType[*provideridentity.GmailCredentialError](err); ok {
				if remediation := credentialErr.Remediation(); remediation != "" {
					return nil, opserr.Invalid(errors.New(remediation))
				}
			}
			return nil, opserr.Internal(fmt.Errorf("authenticated Gmail profile discovery failed: %w", err))
		}
		evidence, err := provideridentity.GmailProfileEvidence(source, address)
		if err != nil {
			return nil, opserr.Invalid(err)
		}
		return evidence, nil
	}

	configured, err := s.cfg.FastmailSourceFor(cliStore, source.ID)
	if err != nil {
		wrapped := fmt.Errorf("resolve [[fastmail]] configuration for source %d: %w", source.ID, err)
		if errors.Is(err, config.ErrFastmailSourceLookup) {
			return nil, opserr.Internal(wrapped)
		}
		return nil, opserr.Invalid(wrapped)
	}
	if configured == nil {
		account := source.Identifier
		if source.DisplayName.Valid && strings.TrimSpace(source.DisplayName.String) != "" {
			account = strings.TrimSpace(source.DisplayName.String)
		}
		return nil, opserr.Invalid(fmt.Errorf(
			"source %d (%s) has no matching [[fastmail]] configuration", source.ID, account,
		))
	}
	inventory := s.fastmailInventoryFactory(configured.APIToken)
	records, err := inventory.ListIdentityRecords(ctx)
	if err != nil {
		return nil, opserr.Internal(fmt.Errorf("fastmail identity inventory request failed: %w", err))
	}
	return provideridentity.Evidence(records), nil
}

func identityDiscoveryTerminalError(err error) identityops.DiscoverError {
	switch opserr.KindOf(err) {
	case opserr.KindInvalid:
		return identityops.DiscoverError{
			Code:    identityOperationErrorPolicy.InvalidCode,
			Message: "Invalid identity discovery request",
		}
	case opserr.KindNotFound:
		return identityops.DiscoverError{
			Code:    identityOperationErrorPolicy.NotFoundCode,
			Message: "Identity discovery target was not found",
		}
	default:
		return identityops.DiscoverError{
			Code:    "internal_error",
			Message: "Failed to discover identities",
		}
	}
}

func discoveryAddedIdentity(outcomes []store.IdentityConfirmationOutcome) bool {
	for _, outcome := range outcomes {
		if outcome.Added {
			return true
		}
	}
	return false
}

func (s *Server) removeCLIIdentity(ctx context.Context, req identityops.RemoveRequest) (identityops.RemoveResult, error) {
	cliStore, apiErr := s.cliStore()
	if apiErr != nil {
		return identityops.RemoveResult{}, apiErr
	}
	cliStore = bindCLIStoreContext(ctx, cliStore)

	result, err := identityops.Remove(ctx, cliStore, req)
	if err != nil {
		return identityops.RemoveResult{}, s.operationError(
			err,
			identityOperationErrorPolicy,
			"Failed to remove identity",
		)
	}
	// An actual deletion (Removed > 0 — the only way Remove succeeds)
	// bumps the account-identity revision and invalidates the
	// message-baked is_from_me flag, so it takes the same
	// skip-synchronous-refresh path as addCLIIdentity: one scheduled
	// background full rebuild and a stale cache report until it lands.
	if result.Removed > 0 {
		s.scheduleAccountIdentityCacheRebuild()
		result.CacheState = identityCacheStateStale
	} else {
		result.CacheState = s.refreshIdentityCacheState(ctx)
	}
	return result, nil
}

// scheduleAccountIdentityCacheRebuild starts a background analytics cache
// build after a mutating account-identity change. Callers report cache_state
// "stale" alongside it, because the is_from_me flag baked into the message
// Parquet shards stays wrong until that build publishes.
//
// The mutation already bumped the store's account-identity revision, so the
// build's own staleness recheck (under the cross-process build lock — see
// buildCacheLocked and HasAccountIdentityDrift in cmd/msgvault/cmd) upgrades
// itself to the full rebuild that re-derives is_from_me, or skips when
// another process repaired the cache first. That recheck is also why
// concurrent mutations are safe without single-flighting here: queued builds
// serialize on the build lock and the redundant ones no-op. Without this
// kick nothing schedules a build at all — the daemon only re-evaluates
// staleness at startup and after syncs — so direction and relationship
// analytics would silently serve stale is_from_me values until then.
func (s *Server) scheduleAccountIdentityCacheRebuild() {
	builder, ok := s.store.(CLICacheBuilder)
	if !ok {
		s.logger.Warn("account identity changed but no cache builder is available; " +
			"is_from_me analytics stay stale until the next cache build")
		return
	}
	// The build outlives the request, but shutdown cancels it. The next
	// build detects the outstanding identity revision and repairs the cache.
	finishIdle, _ := s.idleTracker.BeginMaintenanceWorkContext(s.importContext)
	go func() {
		defer finishIdle()

		// Background gate work, not request work: nothing waits on this
		// build, and it must not preempt a scheduled sync holding the gate.
		done, ok := s.beginBackgroundOperationGateWork(s.importContext, "an analytics cache rebuild")
		if !ok {
			s.logger.Warn("analytics cache rebuild after account identity change did not start; " +
				"is_from_me analytics stay stale until the next cache build")
			return
		}
		defer done()
		discard := func(CLICacheBuildEvent) error { return nil }
		if err := builder.BuildCLICache(s.importContext, false, discard); err != nil && s.importContext.Err() == nil {
			s.logger.Error("analytics cache rebuild after account identity change failed", "error", err)
		}
	}()
}

func (s *Server) operationError(
	err error,
	policy operationErrorPolicy,
	internalMessage string,
) *apiwire.HTTPError {
	switch opserr.KindOf(err) {
	case opserr.KindInvalid:
		return apiwire.NewHTTPError(http.StatusBadRequest, policy.InvalidCode, err.Error())
	case opserr.KindNotFound:
		return apiwire.NewHTTPError(policy.NotFoundStatus, policy.NotFoundCode, err.Error())
	default:
		s.logger.Error(policy.InternalLog, "error", err)
		return apiwire.NewHTTPError(http.StatusInternalServerError, "internal_error", internalMessage)
	}
}

func (s *Server) handleCLIMessage(w http.ResponseWriter, r *http.Request) {
	if s.queryEngineForContext(r.Context()) == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "engine_unavailable", "Query engine not available")
		return
	}
	idStr := r.URL.Query().Get("id")
	if idStr == "" {
		apiwire.WriteError(w, http.StatusBadRequest, "missing_id", "Message id is required")
		return
	}

	msg, err := s.resolveCLIMessage(r, idStr)
	if err != nil {
		if errors.Is(err, query.ErrOriginalMessageTooLarge) {
			apiwire.WriteError(w, http.StatusRequestEntityTooLarge, "remote_message_too_large", "Message content exceeds the remote client byte limit")
			return
		}
		if errors.Is(err, visibility.ErrMessageHidden) {
			s.writeOriginalExportError(w, "resolve message", err)
			return
		}
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve message")
		return
	}
	if msg == nil {
		apiwire.WriteError(w, http.StatusNotFound, cliErrorMessageNotFound, "Message not found")
		return
	}
	if s.refuseCalendarEvent(w, r, msg.MessageType) {
		return
	}

	from := ""
	if len(msg.From) == 1 {
		from = msg.From[0].Email
	}
	msg.SenderAuth = s.senderAuth(r.Context(), msg.ID, msg.SourceID, msg.MessageType, from)
	msg.Readout = s.senderClass(r.Context(), msg.ID, from, msg.SenderAuth)
	if !s.maskMessageDetail(w, r, msg) {
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, cliMessageResponseFromQuery(msg))
}

func (s *Server) handleCLIMessageRaw(w http.ResponseWriter, r *http.Request) {
	if s.queryEngineForContext(r.Context()) == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "engine_unavailable", "Query engine not available")
		return
	}
	idStr := r.URL.Query().Get("id")
	if idStr == "" {
		apiwire.WriteError(w, http.StatusBadRequest, "missing_id", "Message id is required")
		return
	}

	resolver, ok := s.queryEngineForContext(r.Context()).(query.MessageIDResolver)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "engine_unavailable", "Raw message export is not available for this archive engine")
		return
	}
	// Resolve only the ID so the byte limit applies to the raw bytes returned, never the decoded body.
	id, sourceMessageID, err := resolver.ResolveMessageID(r.Context(), idStr)
	if errors.Is(err, query.ErrAmbiguousReference) || errors.Is(err, store.ErrMessageNotFound) {
		s.writeOriginalExportError(w, "resolve raw message", err)
		return
	}
	if err != nil {
		s.logger.Error("failed to resolve CLI raw message", "id", idStr, "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve message")
		return
	}

	raw, err := s.queryEngineForContext(r.Context()).GetMessageRaw(r.Context(), id)
	if err != nil {
		if errors.Is(err, query.ErrOriginalMessageTooLarge) {
			apiwire.WriteError(w, http.StatusRequestEntityTooLarge, "remote_message_too_large", "Message content exceeds the remote client byte limit")
			return
		}
		s.logger.Error("failed to get CLI raw message", "id", id, "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve raw message")
		return
	}
	if raw == nil {
		apiwire.WriteError(w, http.StatusNotFound, cliErrorRawMessageNotFound, "Message raw data not found")
		return
	}

	w.Header().Set("Content-Type", "message/rfc822")
	w.Header().Set("X-Msgvault-Message-Id", strconv.FormatInt(id, 10))
	w.Header().Set("X-Msgvault-Source-Message-Id", sourceMessageID)
	w.WriteHeader(http.StatusOK)
	// #nosec G705 -- stored MIME bytes are served as message/rfc822, not rendered as HTML.
	if _, err := w.Write(raw); err != nil {
		s.logger.Error("failed to write CLI raw message", "id", id, "error", err)
	}
}

func (s *Server) handleCLIAttachment(w http.ResponseWriter, r *http.Request) {
	if s.cfg == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "config_unavailable", "Configuration not available")
		return
	}
	contentHash := r.URL.Query().Get("content_hash")
	if contentHash == "" {
		apiwire.WriteError(w, http.StatusBadRequest, "missing_content_hash", "Content hash is required")
		return
	}
	if err := msgexport.ValidateContentHash(contentHash); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_content_hash", err.Error())
		return
	}
	var attachments []query.AttachmentInfo
	// Scoped reads require a visible candidate. Only the archive catalog can
	// distinguish a hidden hash from an unlinked blob the owner can recover.
	if s.sourceScopedRead(r) {
		var apiErr *apiwire.HTTPError
		attachments, apiErr = s.attachmentCandidatesForRequest(r, contentHash)
		if apiErr != nil {
			apiwire.WriteHTTPError(w, apiErr)
			return
		}
	} else {
		hidden, err := visibility.AttachmentBlobHidden(r.Context(), s.store, contentHash)
		if err != nil {
			s.logger.Error("failed to check attachment visibility", "error", err)
			apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to look up attachment")
			return
		}
		if hidden {
			apiwire.WriteError(w, http.StatusNotFound, "not_found", "Attachment not found")
			return
		}
	}

	if s.blobStore != nil {
		rc, size, err := s.blobStore.OpenStream(store.WithoutReadSnapshotContext(r.Context()), contentHash)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				apiwire.WriteError(w, http.StatusNotFound, "not_found", "Attachment not found")
				return
			}
			s.logger.Error("failed to open CLI attachment", "content_hash", contentHash, "error", err)
			apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve attachment")
			return
		}
		if (size < 0 || size > remoteAttachmentBytes) && s.remoteClientRequest(r) {
			_ = rc.Close()
			apiwire.WriteError(w, http.StatusRequestEntityTooLarge, "remote_attachment_too_large", "Attachment exceeds the remote client byte limit")
			return
		}
		reader, _, apiErr := s.textAttachmentReader(w, r, rc, attachments)
		if reader == nil {
			_ = rc.Close()
			if apiErr != nil {
				apiwire.WriteHTTPError(w, apiErr)
			}
			return
		}
		releaseReadSnapshot(r)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		w.Header().Set("X-Msgvault-Content-Hash", contentHash)
		w.WriteHeader(http.StatusOK)
		_, copyErr := io.Copy(w, reader)
		if err := errors.Join(copyErr, rc.Close()); err != nil {
			s.logger.Error("failed to write CLI attachment", "content_hash", contentHash, "error", err)
		}
		return
	}

	storagePath, err := msgexport.StoragePath(s.cfg.AttachmentsDir(), contentHash)
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_content_hash", err.Error())
		return
	}
	// #nosec G304,G703 -- contentHash is validated as a SHA-256 hex digest and
	// StoragePath anchors it under the configured attachments directory.
	//
	// codeql[go/path-injection] -- StoragePath validates the hash and anchors
	// the resulting path under AttachmentsDir.
	f, err := os.Open(storagePath)
	if err != nil {
		if os.IsNotExist(err) {
			apiwire.WriteError(w, http.StatusNotFound, "not_found", "Attachment not found")
			return
		}
		s.logger.Error("failed to open CLI attachment", "content_hash", contentHash, "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve attachment")
		return
	}
	defer func() { _ = f.Close() }()
	if s.remoteClientRequest(r) {
		info, err := f.Stat()
		if err != nil {
			s.logger.Error("failed to stat CLI attachment", "content_hash", contentHash, "error", err)
			apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve attachment")
			return
		}
		if info.Size() > remoteAttachmentBytes {
			apiwire.WriteError(w, http.StatusRequestEntityTooLarge, "remote_attachment_too_large", "Attachment exceeds the remote client byte limit")
			return
		}
	}

	reader, _, apiErr := s.textAttachmentReader(w, r, f, attachments)
	if reader == nil {
		if apiErr != nil {
			apiwire.WriteHTTPError(w, apiErr)
		}
		return
	}
	releaseReadSnapshot(r)

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Msgvault-Content-Hash", contentHash)
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, reader); err != nil {
		s.logger.Error("failed to write CLI attachment", "content_hash", contentHash, "error", err)
	}
}

func (s *Server) resolveCLIMessage(r *http.Request, idStr string) (*query.MessageDetail, error) {
	var (
		msg *query.MessageDetail
		err error
	)
	if id, parseErr := strconv.ParseInt(idStr, 10, 64); parseErr == nil {
		msg, err = s.queryEngineForContext(r.Context()).GetMessage(r.Context(), id)
		if err != nil {
			if !errors.Is(err, query.ErrOriginalMessageTooLarge) {
				s.logger.Error("failed to get CLI message by id", "id", id, "error", err)
			}
			return nil, err
		}
		// An internal ID outside the grant may still name a granted message's source ID.
		if msg != nil && !s.agentObjectSourceAllowed(r, msg.SourceID) {
			msg = nil
		}
		// A hidden internal ID must not open the message whose provider ID is the same number.
		if resolver, ok := s.queryEngineForContext(r.Context()).(query.MessageIDResolver); ok && msg == nil {
			if _, _, err := resolver.ResolveMessageID(r.Context(), idStr); errors.Is(err, visibility.ErrMessageHidden) {
				return nil, err
			}
		}
	}
	if msg == nil {
		msg, err = s.queryEngineForContext(r.Context()).GetMessageBySourceID(r.Context(), idStr, agentReadSourceIDs(r))
		if err != nil {
			if !errors.Is(err, query.ErrOriginalMessageTooLarge) {
				s.logger.Error("failed to get CLI message by source id", "id", idStr, "error", err)
			}
			return nil, err
		}
	}
	return msg, nil
}

func cliMessageResponseFromQuery(msg *query.MessageDetail) cliMessageResponse {
	return cliMessageResponse{
		Readout:              msg.Readout,
		SenderAuth:           msg.SenderAuth,
		Calendar:             msg.Calendar,
		ID:                   msg.ID,
		SourceMessageID:      msg.SourceMessageID,
		RFC822MessageID:      msg.RFC822MessageID,
		ConversationID:       msg.ConversationID,
		SourceConversationID: msg.SourceConversationID,
		Subject:              msg.Subject,
		MessageType:          msg.MessageType,
		ImportedRecords:      msg.ImportedRecords,
		LinkedMessageIDs:     msg.LinkedMessageIDs,
		IsDraft:              msg.IsDraft,
		IsEdited:             msg.IsEdited,
		Reactions:            msg.Reactions,
		ReplyToMessageID:     msg.ReplyToMessageID,
		RawVersions:          msg.RawVersions,
		RelatedMessageID:     msg.RelatedMessageID,
		Snippet:              msg.Snippet,
		SentAt:               msg.SentAt,
		ReceivedAt:           msg.ReceivedAt,
		DeletedAt:            msg.DeletedAt,
		SizeEstimate:         msg.SizeEstimate,
		HasAttachments:       msg.HasAttachments,
		HiddenTextPresent:    msg.HiddenTextPresent,
		From:                 cliMessageAddresses(msg.From),
		To:                   cliMessageAddresses(msg.To),
		Cc:                   cliMessageAddresses(msg.Cc),
		Bcc:                  cliMessageAddresses(msg.Bcc),
		Labels:               msg.Labels,
		Attachments:          cliMessageAttachments(msg.Attachments),
		BodyText:             msg.BodyText,
		BodyHTML:             msg.BodyHTML,
	}
}

func cliMessageAddresses(addrs []query.Address) []cliMessageAddress {
	out := make([]cliMessageAddress, len(addrs))
	for i, addr := range addrs {
		out[i] = cliMessageAddress{Email: addr.Email, Name: addr.Name}
	}
	return out
}

func cliMessageAttachments(atts []query.AttachmentInfo) []cliMessageAttachment {
	out := make([]cliMessageAttachment, len(atts))
	for i, att := range atts {
		out[i] = cliMessageAttachment{
			ID:          att.ID,
			Filename:    att.Filename,
			MimeType:    att.MimeType,
			Size:        att.Size,
			ContentHash: att.ContentHash,
			Docbank:     att.Docbank,
			URL:         att.URL,
		}
	}
	return out
}

func cliCollectionResponseFromStore(
	st CLIStore,
	coll *store.CollectionWithSources,
) (cliCollectionResponse, error) {
	if coll == nil {
		return cliCollectionResponse{}, nil
	}
	resp := cliCollectionResponse{
		ID:                 coll.ID,
		Name:               coll.Name,
		Description:        coll.Description,
		CreatedAt:          coll.CreatedAt,
		SourceIDs:          append([]int64{}, coll.SourceIDs...),
		MessageCount:       coll.MessageCount,
		SourceDeletedCount: coll.SourceDeletedCount,
		Sources:            make([]cliCollectionSourceResponse, 0, len(coll.SourceIDs)),
	}
	for _, sid := range coll.SourceIDs {
		src, err := st.GetSourceByID(sid)
		if err != nil {
			return cliCollectionResponse{}, fmt.Errorf("get source %d: %w", sid, err)
		}
		item := cliCollectionSourceResponse{
			ID:         src.ID,
			Identifier: src.Identifier,
		}
		if src.DisplayName.Valid {
			item.DisplayName = src.DisplayName.String
		}
		resp.Sources = append(resp.Sources, item)
	}
	return resp, nil
}

func collectCLIIdentityRows(st CLIStore, sourceIDs []int64) ([]cliIdentityRowResponse, error) {
	out := make([]cliIdentityRowResponse, 0)
	for _, sid := range sourceIDs {
		src, err := st.GetSourceByID(sid)
		if err != nil {
			return nil, fmt.Errorf("get source %d: %w", sid, err)
		}
		identifiers, err := st.ListAccountIdentities(sid)
		if err != nil {
			return nil, fmt.Errorf("list identities for source %d: %w", sid, err)
		}
		if len(identifiers) == 0 {
			out = append(out, cliIdentityRowResponse{
				Account:    src.Identifier,
				SourceID:   src.ID,
				SourceType: src.SourceType,
				Signals:    []string{},
				None:       true,
			})
			continue
		}
		for _, ai := range identifiers {
			confirmedAt := ai.ConfirmedAt
			signals := identityops.SplitSignalSet(ai.SourceSignal)
			if signals == nil {
				signals = []string{}
			}
			out = append(out, cliIdentityRowResponse{
				Account:     src.Identifier,
				SourceID:    src.ID,
				SourceType:  src.SourceType,
				Identifier:  ai.Address,
				Signals:     signals,
				ConfirmedAt: &confirmedAt,
			})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Account != out[j].Account {
			return out[i].Account < out[j].Account
		}
		return out[i].Identifier < out[j].Identifier
	})
	return out, nil
}

func parseCLISearchInt(raw string, fallback int) int {
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	return n
}

func statsResponseFromStore(stats *store.Stats) StatsResponse {
	if stats == nil {
		return StatsResponse{}
	}
	return StatsResponse{
		TotalMessages:         stats.MessageCount,
		ActiveMessages:        stats.MessageCount,
		SourceDeletedMessages: stats.SourceDeletedCount,
		TotalThreads:          stats.ThreadCount,
		TotalAccounts:         stats.SourceCount,
		TotalLabels:           stats.LabelCount,
		TotalAttach:           stats.AttachmentCount,
		DatabaseSize:          &stats.DatabaseSize,
	}
}

func resolveCLIReadScope(r *http.Request, st CLIStore, account, collection string) (cliScope, error) {
	id, explicit, err := apiwire.QueryInt64(r, "source_id")
	if err != nil || (!explicit && r.URL.Query().Has("source_id")) {
		return cliScope{}, opserr.Invalid(errors.New("source_id must be a positive integer"))
	}
	if !explicit {
		return resolveCLIStatsScope(r.Context(), st, account, collection)
	}
	if len(r.URL.Query()["source_id"]) != 1 || collection != "" {
		return cliScope{}, opserr.Invalid(errors.New("use source_id only once, and not with account or collection"))
	}
	src, err := sourceops.ResolveExactOneContext(r.Context(), st, sourceops.Selector{Account: account, SourceID: id, SourceIDSet: true})
	if err != nil {
		return cliScope{}, err
	}
	return cliScope{Account: collectionops.Scope{Input: strconv.FormatInt(id, 10), Source: src}}, nil
}

func resolveCLIStatsScope(ctx context.Context, st CLIStore, account, collection string) (cliScope, error) {
	switch {
	case account != "" && collection != "":
		return cliScope{}, opserr.Invalid(errMutuallyExclusiveScope)
	case account != "":
		return resolveCLIAccountScope(ctx, st, account)
	case collection != "":
		return resolveCLICollectionScope(st, collection)
	default:
		return cliScope{}, nil
	}
}

func cliEmptyScopeMessage(account, collection string) string {
	switch {
	case collection != "":
		return fmt.Sprintf("--collection %q has no member accounts", collection)
	case account != "":
		return fmt.Sprintf("--account %q resolved to zero sources", account)
	default:
		return "scope resolved to zero sources"
	}
}

func resolveCLIAccountScope(ctx context.Context, st CLIStore, input string) (cliScope, error) {
	scope, err := collectionops.ResolveAccountContext(ctx, st, input)
	return cliScope{Account: scope}, err
}

func resolveCLICollectionScope(st CLIStore, input string) (cliScope, error) {
	ids, err := st.GetCollectionSourceIDs(input)
	if err != nil {
		return resolveMissingCLICollectionScope(st, input, err)
	}
	return cliScope{Account: collectionops.Scope{Input: input}, Collection: &store.CollectionWithSources{Name: input, SourceIDs: ids}}, nil
}

func resolveMissingCLICollectionScope(st CLIStore, input string, lookupErr error) (cliScope, error) {
	if !errors.Is(lookupErr, store.ErrCollectionNotFound) {
		return cliScope{}, opserr.Internal(fmt.Errorf("look up collection %q: %w", input, lookupErr))
	}
	collScope, err := collectionops.ResolveCollection(st, input)
	return cliScope{Account: collectionops.Scope{Input: collScope.Input}, Collection: collScope.Collection}, err
}

func (s *Server) trackCLIRun(ctx context.Context, id string) (context.Context, func(), bool) {
	s.cliRuns.mu.Lock()
	defer s.cliRuns.mu.Unlock()
	if s.cliRuns.m == nil {
		s.cliRuns.m = make(map[string]context.CancelFunc)
	}
	if _, exists := s.cliRuns.m[id]; exists {
		return ctx, nil, false
	}
	ctx, cancel := context.WithCancel(ctx)
	s.cliRuns.m[id] = cancel
	return ctx, func() {
		s.cliRuns.mu.Lock()
		delete(s.cliRuns.m, id)
		s.cliRuns.mu.Unlock()
		cancel()
	}, true
}

type cliRunStopResponse struct {
	Status string `json:"status"`
}

func (s *Server) handleCancelCLIRun(w http.ResponseWriter, r *http.Request) {
	s.cliRuns.mu.Lock()
	cancel, ok := s.cliRuns.m[r.PathValue("id")]
	if ok {
		cancel()
	}
	s.cliRuns.mu.Unlock()
	if !ok {
		apiwire.WriteError(w, http.StatusNotFound, "run_not_found", "Run not found")
		return
	}
	apiwire.WriteJSON(w, http.StatusAccepted, cliRunStopResponse{Status: "stopping"})
}
