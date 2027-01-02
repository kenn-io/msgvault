package daemonclient

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v7"
	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"go.kenn.io/msgvault/internal/accountops"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/cacheops"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/collectionops"
	"go.kenn.io/msgvault/internal/contentverify"
	"go.kenn.io/msgvault/internal/deletion"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/httpretry"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/jsonexact"
	"go.kenn.io/msgvault/internal/opserr"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/visibility"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

// CLIStats is the CLI-compatible stats response returned by /api/v1/cli/stats.
type CLIStats struct {
	Stats            *store.Stats `json:"stats"`
	ScopeLabel       string       `json:"scope_label,omitempty"`
	ScopeSourceCount int          `json:"scope_source_count,omitzero"`
}

type CLICacheStats = cacheops.CacheStats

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
	Folders               []string
	SkipFolders           []string
}

type CLIVerifyRequest struct {
	Email       string
	SampleSize  int
	SkipDBCheck bool
	JSON        bool
}

type CLIRunRequest struct {
	DrainOnCancel bool              `json:"-"`
	Args          []string          `json:"args"`
	Env           map[string]string `json:"env,omitempty"`
	Cwd           string            `json:"cwd,omitempty"`
	GrantDecided  bool              `json:"-"`
}

type CLIAddCalendarPlanRequest struct {
	Email            string `json:"email"`
	OAuthApp         string `json:"oauth_app,omitempty"`
	OAuthAppExplicit bool   `json:"oauth_app_explicit,omitzero"`
	Headless         bool   `json:"headless,omitzero"`
	Write            bool   `json:"write,omitzero"`
}

type CLIAddCalendarPlan struct {
	NeedsScopeEscalation bool     `json:"needs_scope_escalation"`
	Headline             string   `json:"headline,omitempty"`
	BodyLines            []string `json:"body_lines,omitempty"`
	CancelHint           string   `json:"cancel_hint,omitempty"`
	OAuthApp             string   `json:"oauth_app,omitempty"`
	OAuthAppResolved     bool     `json:"oauth_app_resolved,omitzero"`
	NeedsClientCheck     bool     `json:"needs_client_check,omitzero"`
}

type CLIEmbeddingsPlanRequest struct {
	Operation    string `json:"operation"`
	GenerationID int64  `json:"generation_id"`
	Force        bool   `json:"force,omitzero"`
}

type CLIEmbeddingsPlan struct {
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
	SourceID            *int64 `json:"source_id,omitzero"`
	RemoteDeleteEnabled bool   `json:"remote_delete_enabled,omitzero"`
}

type CLIDeleteStagedPlan struct {
	Stdout                    string   `json:"stdout,omitempty"`
	NeedsExecution            bool     `json:"needs_execution"`
	NeedsConfirmation         bool     `json:"needs_confirmation"`
	ConfirmationMode          string   `json:"confirmation_mode,omitempty"`
	PlannedBatchIDs           []string `json:"planned_batch_ids,omitempty"`
	PlanFingerprint           string   `json:"plan_fingerprint,omitempty"`
	ResolvedSourceID          *int64   `json:"resolved_source_id,omitzero"`
	NeedsScopeEscalation      bool     `json:"needs_scope_escalation,omitzero"`
	ScopeEscalationHeadline   string   `json:"scope_escalation_headline,omitempty"`
	ScopeEscalationBodyLines  []string `json:"scope_escalation_body_lines,omitempty"`
	ScopeEscalationCancelHint string   `json:"scope_escalation_cancel_hint,omitempty"`
	ScopeEscalationAccount    string   `json:"scope_escalation_account,omitempty"`
	ScopeEscalationSourceType string   `json:"scope_escalation_source_type,omitempty"`
	ScopeEscalationOAuthApp   string   `json:"scope_escalation_oauth_app,omitempty"`
	BlockedError              string   `json:"blocked_error,omitempty"`
	RemoteDeleteEnvVar        string   `json:"remote_delete_env_var,omitempty"`
}

type CLIDeletionManifestResult struct {
	ID           string
	MessageCount int
}

type CLIDeduplicatePlanRequest struct {
	Account                    string
	Collection                 string
	Prefer                     string
	ContentHash                bool
	DeleteDupsFromSourceServer bool
}

type CLIDeduplicatePlan struct {
	PrefixStdout string
	Items        []CLIDeduplicatePlanItem
	FooterStdout string
}

type CLIDeduplicatePlanItem struct {
	SourceID             int64
	ScopeLabel           string
	ScopeIsCollection    bool
	Stdout               string
	DuplicateMessages    int
	PendingBackfillCount int64
	PlanFingerprint      string
	NeedsConfirmation    bool
}

type CLIInitDB struct {
	Stats  *store.Stats `json:"stats"`
	Notice string       `json:"notice,omitempty"`
}

type CLISearchRequest struct {
	SourceID       int64
	GroupBy        string
	IncludeSnippet bool
	Query          string
	Account        string
	Collection     string
	DeletionScope  string
	Sort           string
	MessageTypes   []string
	Limit          int
	Offset         int
}

type CLISearch struct {
	Conversations    []query.ConversationHit `json:"conversations,omitzero"`
	HasMore          bool                    `json:"has_more,omitzero"`
	Hints            []query.SearchHint      `json:"hints,omitempty"`
	HybridAvailable  bool                    `json:"hybrid_available,omitzero"`
	Results          []query.MessageSummary  `json:"results"`
	ScopeLabel       string                  `json:"scope_label,omitempty"`
	ScopeSourceCount int                     `json:"scope_source_count,omitzero"`
	// IndexBuilt/IndexedMessages come from pre-0.18 daemons that built the
	// FTS index synchronously inside the search request. Current daemons
	// build in the background and report IndexState ("checking" or
	// "building") instead.
	IndexBuilt      bool   `json:"index_built,omitzero"`
	IndexedMessages int64  `json:"indexed_messages,omitzero"`
	IndexState      string `json:"index_state,omitempty"`
}

type CLIHybridSearchRequest struct {
	Query          string
	Account        string
	Collection     string
	MessageTypes   []string
	Filter         query.MessageFilter
	Mode           string
	Limit          int
	Offset         int
	IncludeMatches bool
	MinScore       float64
	Rerank         *bool
}

type CLIHybridSearch struct {
	Results               []CLIHybridSearchResult
	Generation            CLIHybridGeneration
	TookMS                int64
	Timings               CLIHybridSearchTimings
	PoolSaturated         bool
	Accelerator           string
	ReturnedCount         int
	ScopeLabel            string
	ScopeSourceCount      int
	HasMore               bool
	RankingLimitReached   int
	CandidateLimitReached int
	Rerank                *CLIHybridRerank
}

type CLIHybridSearchTimings struct {
	QueryEmbeddingMS int64 `json:"query_embedding_ms"`
	RetrievalMS      int64 `json:"retrieval_ms"`
	HydrationMS      int64 `json:"hydration_ms"`
	RerankMS         int64 `json:"rerank_ms,omitzero"`
}

// CLIHybridRerank reports the daemon's rerank stage.
type CLIHybridRerank struct {
	Applied    bool   `json:"applied"`
	Model      string `json:"model"`
	Candidates int    `json:"candidates"`
	Fallback   string `json:"fallback,omitempty"`
}

type CLIHybridGeneration struct {
	ID          int64
	Model       string
	Dimension   int
	Fingerprint string
	State       string
}

type CLIHybridSearchResult struct {
	Message          query.MessageSummary
	AttachmentCount  *int64
	ID               int64
	Subject          string
	FromEmail        string
	SentAt           time.Time
	RRFScore         *float64
	BM25Score        *float64
	VectorScore      *float64
	RerankScore      *float64
	SubjectBoosted   bool
	Matches          []CLIHybridSearchMatch
	MatchesTruncated bool
}

type CLIHybridSearchMatch struct {
	CharOffset *int
	Snippet    string
	Line       *int
	Score      float64
}

type SimilarSearchRequest struct {
	SourceID      *int64
	AccountScopes []search.AccountScope
	MessageID     int64
	Limit         int
	Account       string
	MessageType   string
	After         *time.Time
	Before        *time.Time
	HasAttachment *bool
}

type SimilarSearchTimings struct {
	SeedLookupMS int64 `json:"seed_lookup_ms"`
	RetrievalMS  int64 `json:"retrieval_ms"`
	HydrationMS  int64 `json:"hydration_ms"`
}

type SimilarSearch struct {
	SeedMessageID int64
	Returned      int
	Accelerator   string
	Generation    CLIHybridGeneration
	TookMS        int64
	Timings       SimilarSearchTimings
	Messages      []query.MessageSummary
}

type CLIAccount struct {
	VirtualAccounts []store.VirtualAccount `json:"virtual_accounts,omitempty"`

	Identifier         string     `json:"identifier"`
	Alias              string     `json:"alias"`
	HistoryOnly        bool       `json:"history_only"`
	ReanchorRequired   bool       `json:"reanchor_required"`
	Retired            bool       `json:"retired"`
	MergedIntoSourceID int64      `json:"merged_into_source_id"`
	ID                 int64      `json:"id"`
	Email              string     `json:"email"`
	Type               string     `json:"type"`
	DisplayName        string     `json:"display_name"`
	OAuthApp           string     `json:"oauth_app,omitempty"`
	AuthMethod         string     `json:"auth_method,omitempty"`
	MessageCount       int64      `json:"message_count"`
	SourceDeletedCount int64      `json:"source_deleted_count"`
	LastSync           *time.Time `json:"last_sync"`
}

type CLIAccountUpdateRequest = accountops.UpdateRequest
type CLIAccountUpdateResult = accountops.UpdateResult

type CLICollection struct {
	ID                 int64                 `json:"id"`
	Name               string                `json:"name"`
	Description        string                `json:"description,omitempty"`
	CreatedAt          time.Time             `json:"created_at"`
	SourceIDs          []int64               `json:"source_ids"`
	MessageCount       int64                 `json:"message_count"`
	SourceDeletedCount int64                 `json:"source_deleted_count"`
	Sources            []CLICollectionSource `json:"sources,omitempty"`
}

type CLICollectionSource struct {
	ID          int64  `json:"id"`
	Identifier  string `json:"identifier"`
	DisplayName string `json:"display_name,omitempty"`
}

// CLICollectionCreateRequest creates a collection through the CLI API.
type CLICollectionCreateRequest = collectionops.CreateRequest
type CLICollectionRenameRequest = collectionops.RenameRequest

// CLICollectionSourcesRequest adds or removes accounts from a CLI collection.
type CLICollectionSourcesRequest = collectionops.SourcesRequest

// CLICollectionMutationResult is returned by CLI collection mutations.
type CLICollectionMutationResult = collectionops.MutationResult

type CLIIdentityRow struct {
	Account     string     `json:"account"`
	SourceID    int64      `json:"source_id"`
	SourceType  string     `json:"source_type"`
	Identifier  string     `json:"identifier,omitempty"`
	Signals     []string   `json:"signals"`
	ConfirmedAt *time.Time `json:"confirmed_at,omitempty"`
	None        bool       `json:"none,omitzero"`
}

// CLIIdentitiesRequest describes the CLI identity rows to fetch.
type CLIIdentitiesRequest struct {
	Account     string
	Collection  string
	SourceID    int64
	SourceIDSet bool
	PrimaryOnly bool
}

type CLIIdentitySourceSelector = identityops.SourceSelector
type CLIIdentityAddRequest = identityops.AddRequest
type CLIIdentityAddResult = identityops.AddResult
type CLIIdentityRemoveRequest = identityops.RemoveRequest
type CLIIdentityRemoveResult = identityops.RemoveResult
type CLIIdentityImportRequest = identityops.ImportRequest
type CLIIdentityImportResult = identityops.ImportResult

func optionalCLIIdentitySourceID(sourceID int64, isSet bool) *int64 {
	if sourceID == 0 && !isSet {
		return nil
	}
	return &sourceID
}

type CLIDeleteDedupedRequest struct {
	BatchIDs           []string
	AllHidden          bool
	NoBackup           bool
	ExpectedTotal      *int64
	ExpectedBatchCount *int64
	ExpectedBatches    []CLIDeleteDedupedBatch
}

type CLIDeleteDedupedBatch struct {
	ID    string
	Count int64
}

type CLIDeleteDedupedPlan struct {
	Total      int64
	BatchCount int64
	Batches    []CLIDeleteDedupedBatch
}

type CLIDeleteDedupedExecute struct {
	Deleted    int64
	BatchCount int64
	BackupPath string
}

type CLIDeletionPurgeRequest struct {
	SourceID       int64
	Labels         []string
	MessageIDs     []int64
	IncludeSynced  bool
	NoBackup       bool
	ExpectedTotal  *int64
	ExpectedDigest string
}

type CLIDeletionPurgeSource = generated.CliDeletionPurgeSourceResponse

type CLIDeletionPurgePlan struct {
	Labels            []string                 `json:"labels,omitempty"`
	Total             int64                    `json:"total"`
	EstimatedBytes    int64                    `json:"estimated_bytes"`
	MissingIDs        int64                    `json:"missing_ids,omitempty"`
	SyncedActiveCount int64                    `json:"synced_active_count,omitempty"`
	Sources           []CLIDeletionPurgeSource `json:"sources"`
	Digest            string                   `json:"digest"`
}

type CLIDeletionPurgeExecute struct {
	Deleted           int64  `json:"deleted"`
	BackupPath        string `json:"backup_path,omitempty"`
	RemovedLooseBlobs int    `json:"removed_loose_blobs"`
	LooseSweepError   string `json:"loose_sweep_error,omitempty"`
}

type cliRebuildFTSEvent struct {
	Type    string `json:"type"`
	Done    int64  `json:"done,omitzero"`
	Total   int64  `json:"total,omitzero"`
	Indexed int64  `json:"indexed,omitzero"`
	Error   string `json:"error,omitempty"`
}

type cliStreamEvent struct {
	Type  string `json:"type"`
	Data  string `json:"data,omitempty"`
	Error string `json:"error,omitempty"`
}

const (
	apiErrorCodeMessageNotFound = "message_not_found"
	apiErrorCodeMessageHidden   = "message_hidden"
)

// InitCLIArchive runs setup-style startup work through the CLI-compatible API.
func (c *Client) InitCLIArchive(ctx context.Context) (*CLIInitDB, error) {
	resp, err := CLIResponse(c, func(client *apiclient.Client) (*generated.InitCLIArchiveResp, error) {
		return client.InitCLIArchiveWithResponse(ctx)
	})
	if err != nil {
		return nil, err
	}
	return cliInitDBFromGenerated(resp.JSON200), nil
}

// GetCLICacheStats fetches analytics cache statistics through the daemon.
func (c *Client) GetCLICacheStats(ctx context.Context) (*CLICacheStats, error) {
	resp, err := APIResponse(c, func(client *apiclient.Client) (*generated.GetCLICacheStatsResp, error) {
		return client.GetCLICacheStatsWithResponse(ctx)
	})
	if err != nil {
		return nil, err
	}
	return cliCacheStatsFromGenerated(resp.JSON200), nil
}

func (c *Client) BuildCLICache(
	ctx context.Context,
	fullRebuild bool,
	output func(stream, data string) error,
) error {
	options := &generated.BuildCLICacheRequestOptions{}
	if fullRebuild {
		options.Query = &generated.BuildCLICacheQuery{FullRebuild: optionalBool(true)}
	}
	return c.runCLIStream(ctx, "/api/v1/cli/build-cache", "build-cache", options, output)
}

func (c *Client) RunCLISync(
	ctx context.Context,
	req CLISyncRequest,
	output func(stream, data string) error,
) error {
	if req.RefreshLabels {
		if !req.Full {
			return errors.New("label refresh requires a full sync")
		}
	}
	path := "/api/v1/cli/sync"
	if req.Full {
		path = "/api/v1/cli/sync-full"
		return c.runCLIStream(ctx, path, "sync", &generated.SyncFullCLIRequestOptions{
			Query: &generated.SyncFullCLIQuery{
				BuildCache:    optionalBool(req.BuildCache),
				NoBuildCache:  optionalBool(req.NoBuildCache),
				Email:         optionalString(req.Email),
				SourceID:      optionalCLIIdentitySourceID(req.SourceID, req.SourceIDSet),
				Query:         optionalString(req.Query),
				Noresume:      optionalBool(req.NoResume),
				RefreshLabels: optionalBool(req.RefreshLabels),
				Before:        optionalString(req.Before),
				After:         optionalString(req.After),
				Limit:         optionalPositiveInt64(req.Limit),
				Folder:        req.Folders,
				SkipFolder:    req.SkipFolders,
			},
		}, output)
	}
	return c.runCLIStream(ctx, path, "sync", &generated.SyncCLIRequestOptions{
		Query: &generated.SyncCLIQuery{
			RecoverExpiredHistory: optionalBool(req.RecoverExpiredHistory),
			BuildCache:            optionalBool(req.BuildCache),
			NoBuildCache:          optionalBool(req.NoBuildCache),
			Email:                 optionalString(req.Email),
			SourceID:              optionalCLIIdentitySourceID(req.SourceID, req.SourceIDSet),
			Folder:                req.Folders,
			SkipFolder:            req.SkipFolders,
		},
	}, output)
}

// Health fetches the daemon's health and capability information.
func (c *Client) Health(ctx context.Context) (*generated.HealthResponse, error) {
	resp, err := APIResponse(c, func(client *apiclient.Client) (*generated.GetHealthResp, error) {
		return client.GetHealthWithResponse(ctx)
	})
	if err != nil {
		return nil, err
	}
	return resp.JSON200, nil
}

func apiSchemaVersionAtLeast(version, minimum string) bool {
	parse := func(raw string) ([3]int, bool) {
		var parsed [3]int
		parts := strings.Split(raw, ".")
		if len(parts) != len(parsed) {
			return parsed, false
		}
		for i, part := range parts {
			value, err := strconv.Atoi(part)
			if err != nil || value < 0 {
				return parsed, false
			}
			parsed[i] = value
		}
		return parsed, true
	}
	got, gotOK := parse(version)
	want, wantOK := parse(minimum)
	if !gotOK || !wantOK {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return got[i] > want[i]
		}
	}
	return true
}

// APISchemaVersionAtLeast reports whether version satisfies an additive API
// contract minimum. Missing and malformed versions fail closed.
func APISchemaVersionAtLeast(version, minimum string) bool {
	return apiSchemaVersionAtLeast(version, minimum)
}

func (c *Client) RunCLIVerify(
	ctx context.Context,
	req CLIVerifyRequest,
	output func(stream, data string) error,
) error {
	sampleSize := int64(req.SampleSize)
	return c.runCLIStream(ctx, "/api/v1/cli/verify", "verify", &generated.VerifyCLIRequestOptions{
		Query: &generated.VerifyCLIQuery{
			Email:       req.Email,
			Sample:      &sampleSize,
			SkipDBCheck: optionalBool(req.SkipDBCheck),
			JSON:        optionalBool(req.JSON),
		},
	}, output)
}

func (c *Client) RunCLIRepairEncoding(
	ctx context.Context,
	output func(stream, data string) error,
) error {
	return c.runCLIStream(ctx, "/api/v1/cli/repair-encoding", "repair-encoding", nil, output)
}

// RunCLIRepairMessage repairs one Gmail message snapshot or audits stored
// Gmail MIME through the dedicated generated endpoint. The explicit schema
// probe is load-bearing: an older daemon must never receive a request that it
// could reinterpret as a broader sync operation.
func (c *Client) RunCLIRepairMessage(
	ctx context.Context,
	req generated.CLIRepairMessageRequest,
	output func(stream, data string) error,
) error {
	return c.RunCLIRepairMessageWithPreflight(ctx, req, nil, output)
}

// RunCLIRepairMessageWithPreflight runs the caller's credential preflight,
// then opens the dedicated repair stream.
func (c *Client) RunCLIRepairMessageWithPreflight(
	ctx context.Context,
	req generated.CLIRepairMessageRequest,
	preflight func(context.Context) error,
	output func(stream, data string) error,
) error {
	if preflight != nil {
		if err := preflight(ctx); err != nil {
			return err
		}
	}
	return c.runCLIStream(
		ctx,
		"/api/v1/cli/repair-message",
		"repair-message",
		&generated.RepairMessageCLIRequestOptions{Body: &req},
		output,
	)
}

func (c *Client) RunDraft(ctx context.Context, req apiprotocol.DraftRequest, output func(stream, data string) error) error {
	body := generated.RunDraftBody{
		Operation: generated.DraftRequestOperation(req.Operation), DraftID: optionalString(req.DraftID),
		Account: req.Account, SourceID: req.SourceID, From: req.From, To: req.To, Cc: req.Cc, Bcc: req.Bcc,
		Subject: req.Subject, Body: req.Body, Conversation: req.Conversation, ReplyTo: req.ReplyTo, Revision: req.Revision,
		All: optionalBool(req.All), Strict: optionalBool(req.Strict), ValidateOnly: optionalBool(req.ValidateOnly), JSON: optionalBool(req.JSON),
	}
	if req.MessageID != 0 {
		body.MessageID = &req.MessageID
	}
	return c.runCLIStream(ctx, "/api/v1/cli/draft", "run", &generated.RunDraftRequestOptions{Body: &body}, output)
}

func (c *Client) RunCLICommand(
	ctx context.Context,
	req CLIRunRequest,
	output func(stream, data string) error,
) error {
	if req.GrantDecided {
		if c.localDaemonToken == "" {
			return errors.New("grant preflight proof is unavailable for this daemon")
		}
		ctx = context.WithValue(ctx, ownerProofContextKey{}, true)
	}
	if clirun.NeedsOwnerProof(req.Args) && c.localDaemonToken != "" {
		ctx = context.WithValue(ctx, ownerProofContextKey{}, true)
	}
	body := generated.RunCLIBody{Args: req.Args, Env: req.Env, Cwd: optionalString(req.Cwd)}
	if req.DrainOnCancel {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Keep both HTTP contexts alive for the child's checkpoint and summary.
		stream, cancel := context.WithCancel(context.WithoutCancel(ctx))
		defer cancel()
		client := *c
		client.rootContext, client.typedClient = stream, nil
		apiClient, err := client.GeneratedClient()
		if err != nil {
			return err
		}
		id := rand.Text()
		body.RunID = &id
		stop := context.AfterFunc(ctx, func() {
			cancelCtx, release := context.WithTimeout(stream, 5*time.Second)
			defer release()
			if _, err := apiClient.CancelCLIRun(cancelCtx, &generated.CancelCLIRunRequestOptions{PathParams: &generated.CancelCLIRunPath{ID: id}}); err != nil {
				cancel()
			}
		})
		defer stop()
		c, ctx = &client, stream
	}
	return c.runCLIStream(ctx, "/api/v1/cli/run", "run", &generated.RunCLIRequestOptions{Body: &body}, output)
}

func (c *Client) DiscoverCLIIdentities(
	ctx context.Context,
	req identityops.DiscoverRequest,
	onEvent func(identityops.DiscoverEvent) error,
) error {
	resp, err := c.openCLIStream(
		ctx,
		"/api/v1/cli/identities/discover",
		&generated.DiscoverCLIIdentitiesRequestOptions{Body: cliIdentityDiscoverBodyFromRequest(req)},
	)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	seenResult := false
	decoder := jsontext.NewDecoder(resp.Body)
	for {
		var generatedEvent generated.DiscoverEvent
		err := json.UnmarshalDecode(decoder, &generatedEvent)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("decode CLI identity discovery stream: %w", err)
		}
		event := cliIdentityDiscoverEventFromGenerated(generatedEvent)
		switch event.Type {
		case "progress":
			if seenResult {
				return errors.New("identity discovery progress arrived after result")
			}
		case "result":
			if seenResult {
				return errors.New("identity discovery stream returned multiple results")
			}
			if event.Result == nil {
				return errors.New("identity discovery result event has no result")
			}
			seenResult = true
		case "error":
			if seenResult {
				return errors.New("identity discovery error arrived after result")
			}
			if event.Error == nil || event.Error.Code == "" || event.Error.Message == "" {
				return errors.New("identity discovery error event is malformed")
			}
			return event.Error
		default:
			return fmt.Errorf("unknown identity discovery event type %q", event.Type)
		}
		if onEvent != nil {
			if err := onEvent(event); err != nil {
				return err
			}
		}
	}
	if !seenResult {
		return errors.New("identity discovery stream ended without result")
	}
	return nil
}

func (c *Client) PlanCLIAddCalendar(
	ctx context.Context,
	req CLIAddCalendarPlanRequest,
) (*CLIAddCalendarPlan, error) {
	body := generated.PlanCLIAddCalendarBody{
		Email:            req.Email,
		OauthApp:         optionalString(req.OAuthApp),
		OauthAppExplicit: optionalBool(req.OAuthAppExplicit),
		Headless:         optionalBool(req.Headless),
		Write:            optionalBool(req.Write),
	}
	resp, err := CLIResponse(c, func(client *apiclient.Client) (*generated.PlanCLIAddCalendarResp, error) {
		return client.PlanCLIAddCalendarWithResponse(ctx, &generated.PlanCLIAddCalendarRequestOptions{Body: &body})
	})
	if err != nil {
		return nil, err
	}
	return cliAddCalendarPlanFromGenerated(resp.JSON200), nil
}

func (c *Client) PlanCLIEmbeddings(
	ctx context.Context,
	req CLIEmbeddingsPlanRequest,
) (*CLIEmbeddingsPlan, error) {
	body := generated.PlanCLIEmbeddingsBody{
		Operation:    req.Operation,
		GenerationID: req.GenerationID,
		Force:        optionalBool(req.Force),
	}
	resp, err := CLIResponse(c, func(client *apiclient.Client) (*generated.PlanCLIEmbeddingsResp, error) {
		return client.PlanCLIEmbeddingsWithResponse(ctx, &generated.PlanCLIEmbeddingsRequestOptions{Body: &body})
	})
	if err != nil {
		return nil, err
	}
	return cliEmbeddingsPlanFromGenerated(resp.JSON200), nil
}

func (c *Client) PlanCLIDeleteStaged(
	ctx context.Context,
	req CLIDeleteStagedPlanRequest,
) (*CLIDeleteStagedPlan, error) {
	body := generated.PlanCLIDeleteStagedBody{
		Account:             optionalString(req.Account),
		SourceID:            req.SourceID,
		BatchID:             optionalString(req.BatchID),
		DryRun:              optionalBool(req.DryRun),
		List:                optionalBool(req.List),
		Permanent:           optionalBool(req.Permanent),
		RemoteDeleteEnabled: optionalBool(req.RemoteDeleteEnabled),
		Yes:                 optionalBool(req.Yes),
	}
	resp, err := CLIResponse(c, func(client *apiclient.Client) (*generated.PlanCLIDeleteStagedResp, error) {
		return client.PlanCLIDeleteStagedWithResponse(ctx, &generated.PlanCLIDeleteStagedRequestOptions{Body: &body})
	})
	if err != nil {
		return nil, err
	}
	return cliDeleteStagedPlanFromGenerated(resp.JSON200), nil
}

func (c *Client) CreateCLIDeletionManifest(
	ctx context.Context,
	manifest *deletion.Manifest,
) (*CLIDeletionManifestResult, error) {
	if manifest == nil {
		return nil, errors.New("missing deletion manifest")
	}
	body := cliDeletionManifestToGenerated(manifest)
	resp, err := CLIResponse(c, func(client *apiclient.Client) (*generated.CreateCLIDeletionManifestResp, error) {
		return client.CreateCLIDeletionManifestWithResponse(ctx, &generated.CreateCLIDeletionManifestRequestOptions{
			Body: &body,
		})
	})
	if err != nil {
		return nil, err
	}
	return cliDeletionManifestResultFromGenerated(resp.JSON200), nil
}

// SaveManifest adapts Client to deletion manifest saver interfaces.
func (c *Client) SaveManifest(manifest *deletion.Manifest) error {
	_, err := c.CreateCLIDeletionManifest(c.requestContext(), manifest)
	return err
}

func (c *Client) PlanCLIDeduplicate(
	ctx context.Context,
	req CLIDeduplicatePlanRequest,
) (*CLIDeduplicatePlan, error) {
	body := generated.PlanCLIDeduplicateBody{
		Account:                    optionalString(req.Account),
		Collection:                 optionalString(req.Collection),
		Prefer:                     optionalString(req.Prefer),
		ContentHash:                optionalBool(req.ContentHash),
		DeleteDupsFromSourceServer: optionalBool(req.DeleteDupsFromSourceServer),
		PlanProtocol: generated.CLIDeduplicatePlanRequestPlanProtocol(
			apiprotocol.DeduplicatePlanProtocol,
		),
	}
	resp, err := CLIResponse(c, func(client *apiclient.Client) (*generated.PlanCLIDeduplicateResp, error) {
		return client.PlanCLIDeduplicateWithResponse(ctx, &generated.PlanCLIDeduplicateRequestOptions{Body: &body})
	})
	if err != nil {
		return nil, err
	}
	return cliDeduplicatePlanFromGenerated(resp.JSON200), nil
}

// openCLIStream POSTs to a streaming CLI endpoint, retrying while the daemon
// reports another operation in progress, and returns the open response body.
func (c *Client) openCLIStream(
	ctx context.Context,
	path string,
	options runtime.RequestOptions,
) (*http.Response, error) {
	waiter := &operationBusyWaiter{c: c}
	resp, err := backoff.Retry(ctx, func() (*http.Response, error) {
		resp, err := c.DoGeneratedStreamingRequestWithContext(ctx, http.MethodPost, path, options)
		if err != nil {
			return nil, backoff.Permanent(err)
		}
		if resp.StatusCode == http.StatusOK {
			return resp, nil
		}
		err = handleRawErrorResponse(resp, handleCLIRunErrorBody)
		_ = resp.Body.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, backoff.Permanent(ctxErr)
		}
		if _, busy := errors.AsType[*OperationInProgressError](err); !busy || c.busyWaitLimit < 0 {
			return nil, backoff.Permanent(err)
		}
		return nil, err
	}, backoff.WithBackOff(backoff.NewConstantBackOff(operationBusyRetryDelay)),
		backoff.WithMaxTries(0), backoff.WithMaxElapsedTime(0), backoff.WithNotify(waiter.notify))
	if err == nil {
		return resp, nil
	}
	retryErr := backoff.AsRetryError(err)
	if !errors.Is(retryErr.Cause, backoff.ErrPermanent) {
		return nil, ctx.Err()
	}
	return nil, retryErr.LastErr
}

func (c *Client) runCLIStream(
	ctx context.Context,
	path string,
	operation string,
	options runtime.RequestOptions,
	output func(stream, data string) error,
) error {
	resp, err := c.openCLIStream(ctx, path, options)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	return decodeCLIStream(resp.Body, operation, func(event cliStreamEvent) (bool, error) {
		switch event.Type {
		case "stdout", "stderr", "outcome", "exit_code":
			if output != nil && event.Data != "" {
				if err := output(event.Type, event.Data); err != nil {
					return false, err
				}
			}
		case "complete":
			return true, nil
		case "error":
			if event.Error != "" {
				return false, &CLIRunError{code: recognizedStreamErrorCode(event.Error), err: errors.New(event.Error)}
			}
			return false, &CLIRunError{err: fmt.Errorf("%s failed", operation)}
		default:
			return false, nil
		}
		return false, nil
	})
}

// GetCLIStats fetches archive statistics using the CLI-compatible API.
// account and collection are mutually exclusive; leave both empty for global
// archive stats.
func (c *Client) GetCLIStats(
	ctx context.Context,
	account string,
	collection string,
	sourceID int64,
) (*CLIStats, error) {
	resp, err := APIResponse(c, func(client *apiclient.Client) (*generated.GetCLIStatsResp, error) {
		return client.GetCLIStatsWithResponse(ctx, &generated.GetCLIStatsRequestOptions{
			Query: &generated.GetCLIStatsQuery{
				SourceID:   optionalPositiveInt64Value(sourceID),
				Account:    optionalString(account),
				Collection: optionalString(collection),
			},
		})
	})
	if err != nil {
		return nil, err
	}
	return cliStatsFromGenerated(resp.JSON200), nil
}

func (c *Client) GetCLISearch(ctx context.Context, req CLISearchRequest) (*CLISearch, error) {
	if err := rejectQueryAccountScopes(search.ParseOR(req.Query)); err != nil {
		return nil, err
	}
	if req.Sort == "relevance" {
		health, err := c.Health(ctx)
		if err != nil {
			return nil, err
		}
		if health == nil || health.APISchemaVersion == nil || !apiSchemaVersionAtLeast(*health.APISchemaVersion, "5.154.0") {
			return nil, errors.New("keyword relevance sorting requires daemon API schema 5.154.0 or newer; upgrade the daemon")
		}
	}
	resp, err := APIResponse(c, func(client *apiclient.Client) (*generated.SearchCLIResp, error) {
		return client.SearchCLIWithResponse(ctx, &generated.SearchCLIRequestOptions{
			Query: &generated.SearchCLIQuery{
				SourceID:       optionalPositiveInt64Value(req.SourceID),
				Q:              req.Query,
				IncludeSnippet: optionalBool(req.IncludeSnippet),
				GroupBy:        optionalString(req.GroupBy),
				Account:        optionalString(req.Account),
				Collection:     optionalString(req.Collection),
				DeletionScope:  optionalString(req.DeletionScope),
				Sort:           optionalString(req.Sort),
				MessageType:    optionalMessageTypes(req.MessageTypes),
				Limit:          optionalPositiveInt64(req.Limit),
				Offset:         optionalPositiveInt64(req.Offset),
			},
		})
	})
	if err != nil {
		return nil, err
	}
	result := cliSearchFromGenerated(resp.JSON200)
	if req.GroupBy != "" {
		result.Conversations, err = c.conversationsFromGenerated(ctx, resp.JSON200.Conversations)
		if err != nil {
			return nil, err
		}
	}
	for i := range result.Results {
		result.Results[i].WebURL = c.messageWebURL(ctx, result.Results[i].ID)
	}
	return result, nil
}

func (c *Client) GetCLIHybridSearch(
	ctx context.Context,
	req CLIHybridSearchRequest,
) (*CLIHybridSearch, error) {
	if err := rejectQueryAccountScopes(search.Parse(req.Query)); err != nil {
		return nil, err
	}
	resp, err := APIResponse(c, func(client *apiclient.Client) (*generated.SearchMessagesResp, error) {
		return client.SearchMessagesWithResponse(ctx, &generated.SearchMessagesRequestOptions{
			Query: &generated.SearchMessagesQuery{
				Q:               req.Query,
				Mode:            optionalString(req.Mode),
				Explain:         optionalBool(true),
				Account:         optionalString(req.Account),
				Collection:      optionalString(req.Collection),
				MessageType:     optionalMessageTypes(req.MessageTypes),
				PageSize:        optionalPositiveInt64(req.Limit),
				Offset:          optionalPositiveInt64(req.Offset),
				IncludeMatches:  optionalBool(req.IncludeMatches),
				MinScore:        optionalFloat32(req.MinScore),
				Rerank:          req.Rerank,
				Sender:          optionalString(req.Filter.Sender),
				Recipient:       optionalString(req.Filter.Recipient),
				Domain:          optionalString(req.Filter.Domain),
				Label:           optionalString(req.Filter.Label),
				ListID:          optionalString(req.Filter.ListID),
				AccountScopes:   encodedAccountScopes(req.Filter.AccountScopes),
				TimePeriod:      optionalString(req.Filter.TimeRange.Period),
				TimeGranularity: optionalString(timeGranularityToString(req.Filter.TimeRange.Granularity)),
				ConversationID:  req.Filter.ConversationID,
				SourceID:        req.Filter.SourceID,
				AttachmentsOnly: optionalBool(req.Filter.WithAttachmentsOnly),
				After:           optionalTimeRFC3339(req.Filter.After),
				Before:          optionalTimeRFC3339(req.Filter.Before),
			},
		})
	})
	if err != nil {
		return nil, err
	}

	// The generated oneOf wrapper can decode this payload as the FTS arm
	// because both schemas are object-shaped. This adapter only serves
	// vector/hybrid CLI calls, so decode the concrete generated type.
	hybridResp, err := DecodeGeneratedSearchBody[generated.HybridSearchResponse]("CLI hybrid search", resp.Body)
	if err != nil {
		return nil, err
	}
	result, err := cliHybridSearchFromGenerated(hybridResp)
	if err != nil {
		return nil, err
	}
	for i := range result.Results {
		result.Results[i].Message.WebURL = c.messageWebURL(ctx, result.Results[i].Message.ID)
	}
	return result, nil
}

func (c *Client) FindSimilarMessages(
	ctx context.Context,
	req SimilarSearchRequest,
) (*SimilarSearch, error) {
	if err := search.ValidateAccountScopes(req.AccountScopes); err != nil {
		return nil, err
	}
	resp, err := APIResponse(c, func(client *apiclient.Client) (*generated.FindSimilarMessagesResp, error) {
		return client.FindSimilarMessagesWithResponse(ctx, &generated.FindSimilarMessagesRequestOptions{
			Query: &generated.FindSimilarMessagesQuery{
				SourceID:      req.SourceID,
				MessageID:     req.MessageID,
				AccountScopes: encodedAccountScopes(req.AccountScopes),
				Limit:         optionalPositiveInt64(req.Limit),
				Account:       optionalString(req.Account),
				MessageType:   optionalString(req.MessageType),
				After:         optionalTimeRFC3339(req.After),
				Before:        optionalTimeRFC3339(req.Before),
				HasAttachment: req.HasAttachment,
			},
		})
	})
	if err != nil {
		return nil, err
	}
	if resp.JSON200 == nil {
		return &SimilarSearch{}, nil
	}
	accelerator := ""
	if resp.JSON200.Accelerator != nil {
		accelerator = *resp.JSON200.Accelerator
	}
	return &SimilarSearch{
		SeedMessageID: resp.JSON200.SeedMessageID,
		Returned:      int(resp.JSON200.Returned),
		Accelerator:   accelerator,
		Generation: CLIHybridGeneration{
			ID:          resp.JSON200.Generation.ID,
			Model:       resp.JSON200.Generation.Model,
			Dimension:   int(resp.JSON200.Generation.Dimension),
			Fingerprint: resp.JSON200.Generation.Fingerprint,
			State:       resp.JSON200.Generation.State,
		},
		TookMS: resp.JSON200.TookMs,
		Timings: SimilarSearchTimings{
			SeedLookupMS: resp.JSON200.Timings.SeedLookupMs,
			RetrievalMS:  resp.JSON200.Timings.RetrievalMs,
			HydrationMS:  resp.JSON200.Timings.HydrationMs,
		},
		Messages: c.messageSummariesWithURLs(ctx, resp.JSON200.Messages),
	}, nil
}

// GetCLIAccounts lists archived accounts.
func (c *Client) GetCLIAccounts(ctx context.Context) ([]CLIAccount, error) {
	allowPending := func(_ context.Context, req *http.Request) error {
		req.Header.Set(apiprotocol.AllowPendingCountsHeader, "true")
		return nil
	}
	resp, err := APIResponse(c, func(client *apiclient.Client) (*generated.ListCLIAccountsResp, error) {
		return client.ListCLIAccountsWithResponse(ctx, allowPending)
	})
	if err != nil {
		return nil, err
	}
	return cliAccountsFromGenerated(resp.JSON200), nil
}

// errVirtualAccountsUnavailable means the daemon could not read a current
// virtual account catalog, which is different from a catalog with no entries.
var errVirtualAccountsUnavailable = errors.New("virtual account catalog unavailable")

// GetCLIVirtualAccounts reads each source's virtual accounts from
// /cli/accounts, failing when the daemon could not read the catalog.
func (c *Client) GetCLIVirtualAccounts(ctx context.Context) (map[int64][]store.VirtualAccount, error) {
	resp, err := APIResponse(c, func(client *apiclient.Client) (*generated.ListCLIAccountsResp, error) {
		return client.ListCLIAccountsWithResponse(ctx)
	})
	if err != nil {
		return nil, err
	}
	if resp.JSON200 != nil && resp.JSON200.VirtualAccountsUnavailable != nil && *resp.JSON200.VirtualAccountsUnavailable {
		return nil, errVirtualAccountsUnavailable
	}
	out := make(map[int64][]store.VirtualAccount)
	for _, account := range cliAccountsFromGenerated(resp.JSON200) {
		if len(account.VirtualAccounts) > 0 {
			out[account.ID] = account.VirtualAccounts
		}
	}
	return out, nil
}

func (c *Client) UpdateCLIAccount(
	ctx context.Context,
	req CLIAccountUpdateRequest,
) (*CLIAccountUpdateResult, error) {
	var account, email *string
	if req.Account != "" {
		account = &req.Account
	}
	if req.Email != "" {
		email = &req.Email
	}
	var sourceID *int64
	if req.SourceIDSet || req.SourceID != 0 {
		sourceID = &req.SourceID
	}
	var displayName *string
	if req.DisplayName != "" {
		displayName = &req.DisplayName
	}
	resp, err := CLIResponse(c, func(client *apiclient.Client) (*generated.UpdateCLIAccountResp, error) {
		return client.UpdateCLIAccountWithResponse(ctx, &generated.UpdateCLIAccountRequestOptions{
			Body: &generated.UpdateCLIAccountBody{
				Account:     account,
				Email:       email,
				SourceID:    sourceID,
				DisplayName: displayName,
				Alias:       req.Alias, HistoryOnly: req.HistoryOnly, AcceptReanchor: &req.AcceptReanchor,
			},
		})
	})
	if err != nil {
		return nil, err
	}
	return cliAccountUpdateResultFromGenerated(resp.JSON200), nil
}

func (c *Client) GetCLICollections(ctx context.Context) ([]CLICollection, error) {
	resp, err := APIResponse(c, func(client *apiclient.Client) (*generated.ListCLICollectionsResp, error) {
		return client.ListCLICollectionsWithResponse(ctx)
	})
	if err != nil {
		return nil, err
	}
	return cliCollectionsFromGenerated(resp.JSON200), nil
}

func (c *Client) GetCLICollection(ctx context.Context, name string) (*CLICollection, error) {
	resp, err := APIResponseWithNotFound(
		c,
		func(client *apiclient.Client) (*generated.GetCLICollectionResp, error) {
			return client.GetCLICollectionWithResponse(ctx, &generated.GetCLICollectionRequestOptions{
				Query: &generated.GetCLICollectionQuery{Name: name},
			})
		},
		func(*generated.GetCLICollectionResp) error {
			return store.ErrCollectionNotFound
		},
	)
	if err != nil {
		return nil, err
	}
	collection := cliCollectionFromGenerated(resp.JSON200.Collection)
	return &collection, nil
}

func (c *Client) GetCLICollectionMembers(ctx context.Context, name string) (*generated.CliCollectionMembersResponse, error) {
	resp, err := APIResponseWithNotFound(c, func(client *apiclient.Client) (*generated.GetCLICollectionMembersResp, error) {
		return client.GetCLICollectionMembersWithResponse(ctx, &generated.GetCLICollectionMembersRequestOptions{Query: &generated.GetCLICollectionMembersQuery{Name: name}})
	}, func(*generated.GetCLICollectionMembersResp) error { return store.ErrCollectionNotFound })
	if err != nil {
		return nil, err
	}
	return resp.JSON200, nil
}

func (c *Client) CreateCLICollection(
	ctx context.Context,
	req CLICollectionCreateRequest,
) (*CLICollectionMutationResult, error) {
	resp, err := CLIResponse(c, func(client *apiclient.Client) (*generated.CreateCLICollectionResp, error) {
		return client.CreateCLICollectionWithResponse(ctx, &generated.CreateCLICollectionRequestOptions{
			Body: &generated.CreateCLICollectionBody{
				Name:     req.Name,
				Accounts: req.Accounts,
			},
		})
	})
	if err != nil {
		return nil, err
	}
	return cliCollectionMutationResultFromGenerated(resp.JSON200), nil
}

func (c *Client) RenameCLICollection(
	ctx context.Context,
	req CLICollectionRenameRequest,
) (*CLICollectionMutationResult, error) {
	resp, err := CLIResponse(c, func(client *apiclient.Client) (*generated.RenameCLICollectionResp, error) {
		return client.RenameCLICollectionWithResponse(ctx, &generated.RenameCLICollectionRequestOptions{
			Body: &generated.RenameCLICollectionBody{Name: req.Name, NewName: req.NewName},
		})
	})
	if err != nil {
		return nil, err
	}
	return cliCollectionMutationResultFromGenerated(resp.JSON200), nil
}

// ServeMux redirects empty and dot segments, which can target a different collection.
func collectionPathSegment(name string) (string, error) {
	switch name {
	case "":
		return "", opserr.Invalid(collectionops.ErrNameRequired)
	case ".":
		return "%2E", nil
	case "..":
		return "%2E%2E", nil
	default:
		return url.PathEscape(name), nil
	}
}

func (c *Client) AddCLICollectionSources(
	ctx context.Context,
	name string,
	req CLICollectionSourcesRequest,
) (*CLICollectionMutationResult, error) {
	segment, err := collectionPathSegment(name)
	if err != nil {
		return nil, err
	}
	resp, err := CLIResponse(c, func(client *apiclient.Client) (*generated.AddCLICollectionSourcesResp, error) {
		return client.AddCLICollectionSourcesWithResponse(ctx, &generated.AddCLICollectionSourcesRequestOptions{
			PathParams: &generated.AddCLICollectionSourcesPath{Name: segment},
			Body:       &generated.AddCLICollectionSourcesBody{Accounts: req.Accounts},
		})
	})
	if err != nil {
		return nil, err
	}
	return cliCollectionMutationResultFromGenerated(resp.JSON200), nil
}

func (c *Client) RemoveCLICollectionSources(
	ctx context.Context,
	name string,
	req CLICollectionSourcesRequest,
) (*CLICollectionMutationResult, error) {
	segment, err := collectionPathSegment(name)
	if err != nil {
		return nil, err
	}
	resp, err := CLIResponse(c, func(client *apiclient.Client) (*generated.RemoveCLICollectionSourcesResp, error) {
		return client.RemoveCLICollectionSourcesWithResponse(ctx, &generated.RemoveCLICollectionSourcesRequestOptions{
			PathParams: &generated.RemoveCLICollectionSourcesPath{Name: segment},
			Body:       &generated.RemoveCLICollectionSourcesBody{Accounts: req.Accounts},
		})
	})
	if err != nil {
		return nil, err
	}
	return cliCollectionMutationResultFromGenerated(resp.JSON200), nil
}

func (c *Client) DeleteCLICollection(
	ctx context.Context,
	name string,
) (*CLICollectionMutationResult, error) {
	segment, err := collectionPathSegment(name)
	if err != nil {
		return nil, err
	}
	resp, err := CLIResponse(c, func(client *apiclient.Client) (*generated.DeleteCLICollectionResp, error) {
		return client.DeleteCLICollectionWithResponse(ctx, &generated.DeleteCLICollectionRequestOptions{
			PathParams: &generated.DeleteCLICollectionPath{Name: segment},
		})
	})
	if err != nil {
		return nil, err
	}
	return cliCollectionMutationResultFromGenerated(resp.JSON200), nil
}

func (c *Client) GetCLIIdentities(
	ctx context.Context,
	req CLIIdentitiesRequest,
) ([]CLIIdentityRow, error) {
	resp, err := CLIResponse(c, func(client *apiclient.Client) (*generated.ListCLIIdentitiesResp, error) {
		return client.ListCLIIdentitiesWithResponse(ctx, &generated.ListCLIIdentitiesRequestOptions{
			Query: &generated.ListCLIIdentitiesQuery{
				Account:     optionalString(req.Account),
				Collection:  optionalString(req.Collection),
				SourceID:    optionalCLIIdentitySourceID(req.SourceID, req.SourceIDSet),
				PrimaryOnly: optionalBool(req.PrimaryOnly),
			},
		})
	})
	if err != nil {
		return nil, err
	}
	return cliIdentitiesFromGenerated(resp.JSON200), nil
}

func (c *Client) AddCLIIdentity(
	ctx context.Context,
	req CLIIdentityAddRequest,
) (*CLIIdentityAddResult, error) {
	resp, err := CLIResponse(c, func(client *apiclient.Client) (*generated.AddCLIIdentityResp, error) {
		return client.AddCLIIdentityWithResponse(ctx, &generated.AddCLIIdentityRequestOptions{
			Body: &generated.AddCLIIdentityBody{
				Account:    optionalString(req.Account),
				SourceID:   optionalCLIIdentitySourceID(req.SourceID, req.SourceID != 0),
				Identifier: req.Identifier,
				Signal:     req.Signal,
			},
		})
	})
	if err != nil {
		return nil, err
	}
	return cliIdentityAddResultFromGenerated(resp.JSON200), nil
}

func (c *Client) ImportCLIIdentities(
	ctx context.Context,
	req CLIIdentityImportRequest,
) (*CLIIdentityImportResult, error) {
	resp, err := CLIResponse(c, func(client *apiclient.Client) (*generated.ImportCLIIdentitiesResp, error) {
		return client.ImportCLIIdentitiesWithResponse(ctx, &generated.ImportCLIIdentitiesRequestOptions{
			Body: cliIdentityImportBodyFromRequest(req),
		})
	})
	if err != nil {
		return nil, err
	}
	return cliIdentityImportResultFromGenerated(resp.JSON200), nil
}

func (c *Client) RemoveCLIIdentity(
	ctx context.Context,
	req CLIIdentityRemoveRequest,
) (*CLIIdentityRemoveResult, error) {
	resp, err := CLIResponse(c, func(client *apiclient.Client) (*generated.RemoveCLIIdentityResp, error) {
		return client.RemoveCLIIdentityWithResponse(ctx, &generated.RemoveCLIIdentityRequestOptions{
			Body: &generated.RemoveCLIIdentityBody{
				Account:    optionalString(req.Account),
				SourceID:   optionalCLIIdentitySourceID(req.SourceID, req.SourceID != 0),
				Identifier: req.Identifier,
			},
		})
	})
	if err != nil {
		return nil, err
	}
	return cliIdentityRemoveResultFromGenerated(resp.JSON200), nil
}

func (c *Client) PlanCLIDeleteDeduped(
	ctx context.Context,
	req CLIDeleteDedupedRequest,
) (*CLIDeleteDedupedPlan, error) {
	resp, err := CLIResponse(c, func(client *apiclient.Client) (*generated.PlanCLIDeleteDedupedResp, error) {
		return client.PlanCLIDeleteDedupedWithResponse(ctx, &generated.PlanCLIDeleteDedupedRequestOptions{
			Body: cliDeleteDedupedPlanBodyFromRequest(req),
		})
	})
	if err != nil {
		return nil, err
	}
	return cliDeleteDedupedPlanFromGenerated(resp.JSON200), nil
}

func (c *Client) ExecuteCLIDeleteDeduped(
	ctx context.Context,
	req CLIDeleteDedupedRequest,
) (*CLIDeleteDedupedExecute, error) {
	resp, err := CLIResponse(c, func(client *apiclient.Client) (*generated.ExecuteCLIDeleteDedupedResp, error) {
		return client.ExecuteCLIDeleteDedupedWithResponse(ctx, &generated.ExecuteCLIDeleteDedupedRequestOptions{
			Body: cliDeleteDedupedExecuteBodyFromRequest(req),
		})
	})
	if err != nil {
		return nil, err
	}
	return cliDeleteDedupedExecuteFromGenerated(resp.JSON200), nil
}

func (c *Client) PlanCLIDeletionPurge(
	ctx context.Context,
	req CLIDeletionPurgeRequest,
) (*CLIDeletionPurgePlan, error) {
	resp, err := CLIResponse(c, func(client *apiclient.Client) (*generated.PlanCLIDeletionPurgeResp, error) {
		return client.PlanCLIDeletionPurgeWithResponse(ctx, &generated.PlanCLIDeletionPurgeRequestOptions{
			Body: cliDeletionPurgePlanBodyFromRequest(req),
		})
	})
	if err != nil {
		return nil, err
	}
	return cliDeletionPurgePlanFromGenerated(resp.JSON200), nil
}

func (c *Client) ExecuteCLIDeletionPurge(
	ctx context.Context,
	req CLIDeletionPurgeRequest,
) (*CLIDeletionPurgeExecute, error) {
	resp, err := CLIResponse(c, func(client *apiclient.Client) (*generated.ExecuteCLIDeletionPurgeResp, error) {
		return client.ExecuteCLIDeletionPurgeWithResponse(ctx, &generated.ExecuteCLIDeletionPurgeRequestOptions{
			Body: cliDeletionPurgeExecuteBodyFromRequest(req),
		})
	})
	if err != nil {
		return nil, err
	}
	return cliDeletionPurgeExecuteFromGenerated(resp.JSON200), nil
}

func (c *Client) RebuildCLIFTS(
	ctx context.Context,
	progress func(done, total int64),
) (int64, error) {
	resp, err := c.openCLIStream(ctx, "/api/v1/cli/rebuild-fts", nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()

	var indexed int64
	err = decodeCLIStream(resp.Body, "rebuild FTS", func(event cliRebuildFTSEvent) (bool, error) {
		switch event.Type {
		case "progress":
			if progress != nil {
				progress(event.Done, event.Total)
			}
		case "complete":
			indexed = event.Indexed
			return true, nil
		case "error":
			if event.Error != "" {
				return false, errors.New(event.Error)
			}
			return false, errors.New("rebuild FTS failed")
		default:
			return false, nil
		}
		return false, nil
	})
	if err != nil {
		return 0, err
	}
	return indexed, nil
}

func (c *Client) GetCLIMessage(ctx context.Context, id string) (*query.MessageDetail, error) {
	return c.GetCLIMessageWithOptions(ctx, id, true)
}

func (c *Client) GetCLIMessageWithOptions(ctx context.Context, id string, includeSenderClass bool) (*query.MessageDetail, error) {
	q := &generated.GetCLIMessageQuery{ID: id}
	if !includeSenderClass {
		q.IncludeSenderClass = &includeSenderClass
	}
	resp, err := APIResponseWithNotFound(
		c,
		func(client *apiclient.Client) (*generated.GetCLIMessageResp, error) {
			return client.GetCLIMessageWithResponse(ctx, &generated.GetCLIMessageRequestOptions{
				Query: q,
			})
		},
		func(resp *generated.GetCLIMessageResp) error {
			if err := originalExportError(APIResponseError(resp, nil)); errors.Is(err, visibility.ErrMessageHidden) {
				return err
			}
			return fmt.Errorf("message %s: %w", id, store.ErrMessageNotFound)
		},
	)
	if err != nil {
		return nil, err
	}
	message := cliMessageDetailFromGenerated(resp.JSON200)
	if message != nil {
		message.WebURL = c.messageWebURL(ctx, message.ID)
	}
	return message, nil
}

func (c *Client) GetCLIAttachment(ctx context.Context, contentHash string) ([]byte, error) {
	resp, err := APIResponseWithNotFound(
		c,
		func(client *apiclient.Client) (*generated.GetCLIAttachmentResp, error) {
			return client.GetCLIAttachmentWithResponse(ctx, &generated.GetCLIAttachmentRequestOptions{
				Query: &generated.GetCLIAttachmentQuery{ContentHash: contentHash},
			})
		},
		func(*generated.GetCLIAttachmentResp) error {
			return fmt.Errorf("attachment %s: %w", contentHash, fs.ErrNotExist)
		},
	)
	if err != nil {
		return nil, err
	}
	if err := contentverify.VerifyBytes(resp.Body, contentHash); err != nil {
		return nil, fmt.Errorf("verify downloaded attachment %s: %w", contentHash, err)
	}
	return resp.Body, nil
}

func (c *Client) ReadAttachment(ctx context.Context, contentHash string) ([]byte, error) {
	return c.GetCLIAttachment(ctx, contentHash)
}

func (c *Client) OpenCLIAttachment(ctx context.Context, contentHash string) (io.ReadCloser, error) {
	resp, err := c.DoGeneratedRequestWithContext(
		ctx,
		http.MethodGet,
		"/api/v1/cli/attachment",
		&generated.GetCLIAttachmentRequestOptions{
			Query: &generated.GetCLIAttachmentQuery{ContentHash: contentHash},
		},
	)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode == http.StatusNotFound {
		_ = resp.Body.Close()
		return nil, opserr.NotFound(fmt.Errorf("attachment not found: %s", contentHash))
	}
	if resp.StatusCode != http.StatusOK {
		defer func() { _ = resp.Body.Close() }()
		return nil, HandleErrorResponse(resp)
	}
	verified, err := contentverify.NewReadCloser(resp.Body, contentHash)
	if err != nil {
		return nil, errors.Join(err, resp.Body.Close())
	}
	return verified, nil
}

type CacheBuildAccepted struct {
	Status string                `json:"status"`
	JobID  string                `json:"job_id"`
	Cache  *query.CacheFreshness `json:"cache,omitempty"`
}

// WaitForCacheBuild waits until the accepted job has published or verified
// the cache. Canceling the wait leaves the daemon-owned job running.
func (c *Client) WaitForCacheBuild(ctx context.Context, jobID string) error {
	if jobID == "" {
		return errors.New("analytics cache build response is missing a job ID")
	}
	for {
		resp, err := CLIResponse(c, func(client *apiclient.Client) (*generated.GetCacheBuildStatusResp, error) {
			return client.GetCacheBuildStatusWithResponse(ctx, &generated.GetCacheBuildStatusRequestOptions{
				PathParams: &generated.GetCacheBuildStatusPath{JobID: jobID},
			})
		})
		if err != nil {
			return fmt.Errorf("get analytics cache build %s: %w", jobID, err)
		}
		status := resp.JSON200
		switch status.Status {
		case "published":
			return nil
		case "failed":
			if message := stringValue(status.ErrorData); message != "" {
				return fmt.Errorf("analytics cache build %s failed: %s", jobID, message)
			}
			return fmt.Errorf("analytics cache build %s failed", jobID)
		case "queued", "running":
		default:
			return fmt.Errorf("analytics cache build %s has unexpected status %q", jobID, status.Status)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (c *Client) RunSQLQuery(ctx context.Context, sql string) (*query.QueryResult, error) {
	result, accepted, err := c.RunSQLQueryWithFresh(ctx, sql, false)
	if err != nil {
		return nil, err
	}
	if accepted != nil {
		return nil, fmt.Errorf("analytics cache build accepted: %s", accepted.JobID)
	}
	return result, nil
}

func (c *Client) RunSQLQueryWithFresh(ctx context.Context, sql string, fresh bool) (*query.QueryResult, *CacheBuildAccepted, error) {
	// CLIResponse surfaces the daemon's user-facing message (e.g. the read-only
	// guard rejection) directly, without the "API error (400)" wrapper.
	body := &generated.RunQueryBody{SQL: sql}
	if fresh {
		body.Fresh = &fresh
	}
	resp, err := CLIResponseWithStatuses(c, []int{http.StatusOK, http.StatusAccepted}, func(client *apiclient.Client) (*generated.RunQueryResp, error) {
		return client.RunQueryWithResponse(ctx, &generated.RunQueryRequestOptions{
			Body: body,
		})
	})
	if err != nil {
		return nil, nil, err
	}
	return sqlQueryResponse(resp.StatusCode, resp.Body)
}

func (c *Client) RunArchiveSQLQueryWithFresh(ctx context.Context, sql string, fresh bool) (*query.QueryResult, *CacheBuildAccepted, error) {
	body := &generated.RunArchiveQueryBody{SQL: sql}
	if fresh {
		body.Fresh = &fresh
	}
	resp, err := generatedResponse(c, func(client *apiclient.Client) (*generated.RunArchiveQueryResp, error) {
		return client.RunArchiveQueryWithResponse(ctx, &generated.RunArchiveQueryRequestOptions{Body: body})
	}, archiveSQLResponseError)
	if err != nil {
		return nil, nil, err
	}
	return sqlQueryResponse(resp.StatusCode, resp.Body)
}

func archiveSQLResponseError(response any, requestErr error) error {
	err := responseError(response, requestErr, []int{http.StatusOK, http.StatusAccepted}, handleCLIErrorBody)
	apiErr, ok := errors.AsType[*APIError](err)
	if ok && apiErr.Status == http.StatusTooManyRequests && apiErr.Code == "rate_limit_exceeded" {
		if resp, ok := response.(*generated.RunArchiveQueryResp); ok && resp.HTTPResponse != nil {
			apiErr.RetryAfter, _ = httpretry.ParseRetryAfter(resp.HTTPResponse.Header.Get("Retry-After"), 0, time.Now())
		}
	}
	return err
}

func sqlQueryResponse(statusCode int, body []byte) (*query.QueryResult, *CacheBuildAccepted, error) {
	if statusCode == http.StatusAccepted {
		var accepted CacheBuildAccepted
		if err := json.Unmarshal(body, &accepted); err != nil {
			return nil, nil, fmt.Errorf("decode cache build acceptance: %w", err)
		}
		return nil, &accepted, nil
	}
	result, err := queryResultFromBody(body)
	return result, nil, err
}

// queryResultFromBody re-decodes the raw response body with UseNumber so
// numeric cells stay json.Number. The generated client's plain
// json.Unmarshal turns every number into float64, which loses precision
// above 2^53 and renders in scientific notation.
func queryResultFromBody(body []byte) (*query.QueryResult, error) {
	if len(body) == 0 {
		return &query.QueryResult{}, nil
	}
	dec := jsontext.NewDecoder(bytes.NewReader(body), jsonexact.PreserveNumbers)

	var result query.QueryResult
	if err := json.UnmarshalDecode(dec, &result); err != nil {
		return nil, fmt.Errorf("decode query result: %w", err)
	}
	return &result, nil
}

func cliAccountUpdateResultFromGenerated(result *generated.UpdateResult) *CLIAccountUpdateResult {
	if result == nil {
		return &CLIAccountUpdateResult{}
	}
	return &CLIAccountUpdateResult{
		Email:       result.Email,
		DisplayName: result.DisplayName,
		Identifier:  result.Identifier, Alias: result.Alias, HistoryOnly: result.HistoryOnly, ReanchorRequired: result.ReanchorRequired,
	}
}

// messageWebURL opens the selected daemon's direct message route.
// Message IDs are local to that daemon.
func (c *Client) messageWebURL(ctx context.Context, id int64) string {
	if id <= 0 {
		return ""
	}
	return fmt.Sprintf("%s/messages/%d", apiprotocol.BrowserOrigin(ctx, c.currentDaemonURL()), id)
}

func (c *Client) messageSummariesWithURLs(ctx context.Context, messages []generated.MessageSummary) []query.MessageSummary {
	result := messageSummariesFromGenerated(messages)
	for i := range result {
		result[i].WebURL = c.messageWebURL(ctx, result[i].ID)
	}
	return result
}

// OpenMessageExport streams msgvault-message-export/1 JSON Lines for the
// request. The caller closes the body; a stream without the completion record
// is truncated.
func (c *Client) OpenMessageExport(ctx context.Context, request export.MessagesRequest) (io.ReadCloser, error) {
	query := &generated.ExportCLIMessagesQuery{
		Start:       request.Start.Format(time.RFC3339Nano),
		End:         request.End.Format(time.RFC3339Nano),
		MessageType: request.MessageTypes,
	}
	for _, selector := range request.Sources {
		query.Source = append(query.Source, selector.SourceType+":"+selector.Identifier)
	}
	if request.PersonID != nil {
		query.PersonID = request.PersonID
	}
	resp, err := c.DoGeneratedRequestWithContext(ctx, http.MethodGet, "/api/v1/cli/messages/export",
		&generated.ExportCLIMessagesRequestOptions{Query: query})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer func() { _ = resp.Body.Close() }()
		return nil, HandleErrorResponse(resp)
	}
	return resp.Body, nil
}
