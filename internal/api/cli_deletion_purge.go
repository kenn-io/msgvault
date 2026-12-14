package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/opserr"
	"go.kenn.io/msgvault/internal/sourceops"
	"go.kenn.io/msgvault/internal/store"
)

// CLIDeletionPurgeResult captures the committed outcome of executing a local
// archive purge on the daemon host.
type CLIDeletionPurgeResult struct {
	Deleted           int64
	BackupPath        string
	RemovedLooseBlobs int
	Vacuumed          bool
	LooseSweepError   string
	RepackWarning     string
}

// CLIDeletionPurgeStore exposes SQLite local message purge planning and
// execution through the daemon.
type CLIDeletionPurgeStore interface {
	PlanCLIDeletionPurge(ctx context.Context, filter store.PurgeFilter) (store.PurgePlan, error)
	ExecuteCLIDeletionPurge(
		ctx context.Context,
		filter store.PurgeFilter,
		expectedTotal int64,
		expectedDigest string,
		noBackup bool,
	) (CLIDeletionPurgeResult, error)
	ResolveCLIDeletionPurgeSource(ctx context.Context, selector sourceops.Selector) (*store.Source, error)
}

type cliDeletionPurgeScope struct {
	SourceID   int64
	Account    string
	Labels     []string
	MessageIDs []int64
}

type cliDeletionPurgePlanRequest struct {
	SourceID   int64    `json:"source_id,omitempty"`
	Account    string   `json:"account,omitempty"`
	Labels     []string `json:"labels,omitempty"`
	MessageIDs []int64  `json:"message_ids,omitempty"`
}

func (r cliDeletionPurgePlanRequest) scope() cliDeletionPurgeScope {
	return cliDeletionPurgeScope(r)
}

type cliDeletionPurgeExecuteRequest struct {
	SourceID       int64    `json:"source_id,omitempty"`
	Account        string   `json:"account,omitempty"`
	Labels         []string `json:"labels,omitempty"`
	MessageIDs     []int64  `json:"message_ids,omitempty"`
	IncludeSynced  bool     `json:"include_synced,omitempty"`
	NoBackup       bool     `json:"no_backup,omitempty"`
	ExpectedTotal  *int64   `json:"expected_total,omitempty"`
	ExpectedDigest string   `json:"expected_digest,omitempty"`
}

func (r cliDeletionPurgeExecuteRequest) scope() cliDeletionPurgeScope {
	return cliDeletionPurgeScope{
		SourceID:   r.SourceID,
		Account:    r.Account,
		Labels:     r.Labels,
		MessageIDs: r.MessageIDs,
	}
}

type cliDeletionPurgeSourceResponse struct {
	SourceID           int64  `json:"source_id"`
	SourceType         string `json:"source_type"`
	Identifier         string `json:"identifier"`
	DisplayName        string `json:"display_name,omitempty"`
	Synced             bool   `json:"synced"`
	ActiveCount        int64  `json:"active_count"`
	SourceDeletedCount int64  `json:"source_deleted_count"`
	DedupHiddenCount   int64  `json:"dedup_hidden_count"`
	EstimatedBytes     int64  `json:"estimated_bytes"`
}

type cliDeletionPurgePlanResponse struct {
	Labels                []string                         `json:"labels,omitempty"`
	Total                 int64                            `json:"total"`
	EstimatedBytes        int64                            `json:"estimated_bytes"`
	ManagedDraftsRetained int64                            `json:"managed_drafts_retained,omitempty"`
	MissingIDs            int64                            `json:"missing_ids,omitempty"`
	SyncedActiveCount     int64                            `json:"synced_active_count,omitempty"`
	Sources               []cliDeletionPurgeSourceResponse `json:"sources"`
	Digest                string                           `json:"digest,omitempty"`
}

type cliDeletionPurgeExecuteResponse struct {
	Deleted           int64  `json:"deleted"`
	BackupPath        string `json:"backup_path,omitempty"`
	RemovedLooseBlobs int    `json:"removed_loose_blobs"`
	Vacuumed          bool   `json:"vacuumed"`
	LooseSweepError   string `json:"loose_sweep_error,omitempty"`
	RepackWarning     string `json:"repack_warning,omitempty"`
}

type cliDeletionPurgePlanInput struct {
	Body cliDeletionPurgePlanRequest
}

type cliDeletionPurgePlanOutput struct {
	Body cliDeletionPurgePlanResponse
}

type cliDeletionPurgeExecuteInput struct {
	Body cliDeletionPurgeExecuteRequest
}

type cliDeletionPurgeExecuteOutput struct {
	Body cliDeletionPurgeExecuteResponse
}

var deletionPurgeOperationErrorPolicy = operationErrorPolicy{
	InvalidCode:    "invalid_purge_filter",
	NotFoundCode:   "source_not_found",
	NotFoundStatus: http.StatusNotFound,
	InternalLog:    "failed CLI deletion purge operation",
}

func (s *Server) registerCLIDeletionPurgeHumaRoutes(api huma.API) {
	huma.Register(api, withAPIKeySecurity(huma.Operation{
		OperationID:      "planCLIDeletionPurge",
		Method:           http.MethodPost,
		Path:             "/cli/deletion-purge/plan",
		Tags:             []string{cliRouteTag},
		Summary:          "Plan a local archive message purge for CLI use",
		SkipValidateBody: true,
		Errors: []int{
			http.StatusBadRequest,
			http.StatusNotFound,
			http.StatusConflict,
			http.StatusInternalServerError,
			http.StatusServiceUnavailable,
		},
	}), func(ctx context.Context, input *cliDeletionPurgePlanInput) (*cliDeletionPurgePlanOutput, error) {
		result, err := s.planCLIDeletionPurge(ctx, input.Body)
		if err != nil {
			return nil, err
		}
		return &cliDeletionPurgePlanOutput{Body: result}, nil
	})

	huma.Register(api, withAPIKeySecurity(huma.Operation{
		OperationID:      "executeCLIDeletionPurge",
		Method:           http.MethodPost,
		Path:             "/cli/deletion-purge",
		Tags:             []string{cliRouteTag},
		Summary:          "Permanently purge selected messages from the local archive for CLI use",
		SkipValidateBody: true,
		Errors: []int{
			http.StatusBadRequest,
			http.StatusNotFound,
			http.StatusConflict,
			http.StatusInternalServerError,
			http.StatusServiceUnavailable,
		},
	}), func(ctx context.Context, input *cliDeletionPurgeExecuteInput) (*cliDeletionPurgeExecuteOutput, error) {
		result, err := s.executeCLIDeletionPurge(ctx, input.Body)
		if err != nil {
			return nil, err
		}
		return &cliDeletionPurgeExecuteOutput{Body: result}, nil
	})
}

func (s *Server) cliDeletionPurgeStore() (CLIDeletionPurgeStore, *apiHTTPError) {
	if s.store == nil {
		return nil, cliStoreUnavailableError()
	}
	purgeStore, ok := s.store.(CLIDeletionPurgeStore)
	if !ok {
		return nil, cliStoreUnavailableError()
	}
	return purgeStore, nil
}

func (s *Server) resolveCLIDeletionPurgeFilter(
	ctx context.Context,
	purgeStore CLIDeletionPurgeStore,
	scope cliDeletionPurgeScope,
) (store.PurgeFilter, *apiHTTPError) {
	account := strings.TrimSpace(scope.Account)
	if scope.SourceID < 0 {
		return store.PurgeFilter{}, newAPIHTTPError(http.StatusBadRequest, "invalid_purge_filter", "source_id must be positive")
	}
	if scope.SourceID > 0 && account != "" {
		return store.PurgeFilter{}, newAPIHTTPError(http.StatusBadRequest, "invalid_purge_filter", "--source-id and --account are mutually exclusive")
	}
	if len(scope.MessageIDs) > 0 && (len(scope.Labels) > 0 || scope.SourceID > 0 || account != "") {
		return store.PurgeFilter{}, newAPIHTTPError(http.StatusBadRequest, "invalid_purge_filter", "--ids cannot be combined with --label, --source-id, or --account")
	}

	var sourceID int64
	if scope.SourceID > 0 || account != "" {
		source, err := purgeStore.ResolveCLIDeletionPurgeSource(ctx, sourceops.Selector{
			Account:     account,
			SourceID:    scope.SourceID,
			SourceIDSet: scope.SourceID > 0,
		})
		if err != nil {
			return store.PurgeFilter{}, s.cliDeletionPurgeError(err)
		}
		sourceID = source.ID
	}

	filter, err := store.NormalizePurgeFilter(store.PurgeFilter{
		SourceID:   sourceID,
		Labels:     scope.Labels,
		MessageIDs: scope.MessageIDs,
	})
	if err != nil {
		return store.PurgeFilter{}, s.cliDeletionPurgeError(err)
	}
	return filter, nil
}

func (s *Server) planCLIDeletionPurge(
	ctx context.Context,
	req cliDeletionPurgePlanRequest,
) (cliDeletionPurgePlanResponse, error) {
	purgeStore, apiErr := s.cliDeletionPurgeStore()
	if apiErr != nil {
		return cliDeletionPurgePlanResponse{}, apiErr
	}
	filter, apiErr := s.resolveCLIDeletionPurgeFilter(ctx, purgeStore, req.scope())
	if apiErr != nil {
		return cliDeletionPurgePlanResponse{}, apiErr
	}
	plan, err := purgeStore.PlanCLIDeletionPurge(ctx, filter)
	if err != nil {
		return cliDeletionPurgePlanResponse{}, s.cliDeletionPurgeError(err)
	}
	return cliDeletionPurgePlanFromStore(plan), nil
}

func (s *Server) executeCLIDeletionPurge(
	ctx context.Context,
	req cliDeletionPurgeExecuteRequest,
) (cliDeletionPurgeExecuteResponse, error) {
	purgeStore, apiErr := s.cliDeletionPurgeStore()
	if apiErr != nil {
		return cliDeletionPurgeExecuteResponse{}, apiErr
	}
	filter, apiErr := s.resolveCLIDeletionPurgeFilter(ctx, purgeStore, req.scope())
	if apiErr != nil {
		return cliDeletionPurgeExecuteResponse{}, apiErr
	}
	if req.ExpectedTotal == nil || *req.ExpectedTotal < 0 {
		return cliDeletionPurgeExecuteResponse{}, newAPIHTTPError(
			http.StatusBadRequest,
			"invalid_purge_request",
			"expected_total is required for purge execution",
		)
	}
	if *req.ExpectedTotal > 0 && strings.TrimSpace(req.ExpectedDigest) == "" {
		return cliDeletionPurgeExecuteResponse{}, newAPIHTTPError(
			http.StatusBadRequest,
			"invalid_purge_request",
			"expected_digest is required for purge execution",
		)
	}

	// Pre-check drift and synced-source opt-in before acquiring the attachment
	// lease or writing a pre-delete backup. ExecutePurgeContext re-verifies the
	// exact total and digest inside the write transaction.
	current, err := purgeStore.PlanCLIDeletionPurge(ctx, filter)
	if err != nil {
		return cliDeletionPurgeExecuteResponse{}, s.cliDeletionPurgeError(err)
	}
	if current.Total != *req.ExpectedTotal || current.Digest != req.ExpectedDigest {
		return cliDeletionPurgeExecuteResponse{}, newAPIHTTPError(
			http.StatusConflict,
			"purge_plan_changed",
			"Purge plan changed after preview; rerun 'msgvault deletion purge'",
		)
	}
	if !req.IncludeSynced {
		if msg := syncedPurgeRefusalMessage(current); msg != "" {
			return cliDeletionPurgeExecuteResponse{}, newAPIHTTPError(
				http.StatusConflict,
				"synced_source_requires_opt_in",
				msg,
			)
		}
	}
	if current.Total == 0 {
		return cliDeletionPurgeExecuteResponse{}, nil
	}

	result, err := purgeStore.ExecuteCLIDeletionPurge(ctx, filter, *req.ExpectedTotal, req.ExpectedDigest, req.NoBackup)
	if err != nil {
		return cliDeletionPurgeExecuteResponse{}, s.cliDeletionPurgeError(err)
	}
	return cliDeletionPurgeExecuteResponse(result), nil
}

func isSyncedPurgeSource(src store.PurgeSourceSummary) bool {
	if src.HistoryOnly || src.MergedIntoSourceID != 0 {
		return false
	}
	return classifySourceScheduling(src.SourceType, src.Identifier).kind != sourceScheduleNonSchedulable
}

func cliDeletionPurgePlanFromStore(plan store.PurgePlan) cliDeletionPurgePlanResponse {
	sources := make([]cliDeletionPurgeSourceResponse, 0, len(plan.Sources))
	var syncedActive int64
	for _, src := range plan.Sources {
		synced := isSyncedPurgeSource(src)
		if synced {
			syncedActive += src.ActiveCount
		}
		sources = append(sources, cliDeletionPurgeSourceResponse{
			SourceID:           src.SourceID,
			SourceType:         src.SourceType,
			Identifier:         src.Identifier,
			DisplayName:        src.DisplayName,
			Synced:             synced,
			ActiveCount:        src.ActiveCount,
			SourceDeletedCount: src.SourceDeletedCount,
			DedupHiddenCount:   src.DedupHiddenCount,
			EstimatedBytes:     src.EstimatedBytes,
		})
	}
	return cliDeletionPurgePlanResponse{
		Labels:                plan.Labels,
		Total:                 plan.Total,
		EstimatedBytes:        plan.EstimatedBytes,
		ManagedDraftsRetained: plan.ManagedDraftsRetained,
		MissingIDs:            plan.MissingIDs,
		SyncedActiveCount:     syncedActive,
		Sources:               sources,
		Digest:                plan.Digest,
	}
}

func syncedPurgeRefusalMessage(plan store.PurgePlan) string {
	var total int64
	var names []string
	for _, src := range plan.Sources {
		if !isSyncedPurgeSource(src) || src.ActiveCount == 0 {
			continue
		}
		total += src.ActiveCount
		names = append(names, fmt.Sprintf("%s:%s (id=%d)", src.SourceType, src.Identifier, src.SourceID))
	}
	if total == 0 {
		return ""
	}
	return fmt.Sprintf(
		"selection includes %d active message(s) in synced source(s) (%s) that a future sync may re-archive; pass --include-synced to include them or narrow with --source-id",
		total,
		strings.Join(names, ", "),
	)
}

func (s *Server) cliDeletionPurgeError(err error) *apiHTTPError {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, store.ErrPurgeUnsupported), errors.Is(err, store.ErrGCUnsupported):
		return newAPIHTTPError(http.StatusBadRequest, "purge_unsupported", store.ErrPurgeUnsupported.Error())
	case errors.Is(err, store.ErrPurgeFilterInvalid):
		return newAPIHTTPError(http.StatusBadRequest, "invalid_purge_filter", err.Error())
	case errors.Is(err, store.ErrPurgePlanChanged):
		return newAPIHTTPError(http.StatusConflict, "purge_plan_changed", "Purge plan changed after preview; rerun 'msgvault deletion purge'")
	default:
		if _, ok := errors.AsType[*opserr.Error](err); ok {
			return s.operationError(err, deletionPurgeOperationErrorPolicy, "Deletion purge failed")
		}
		s.logger.Error("failed CLI deletion purge operation", "error", err)
		return newAPIHTTPError(http.StatusInternalServerError, "purge_failed", fmt.Sprintf("Local purge failed: %v", err))
	}
}
