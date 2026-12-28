package api

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/deletion"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/search"
)

// stageDeletionSampleSize caps the dry-run Gmail-ID preview.
const stageDeletionSampleSize = 10

// deletionMessageIDResolver is the optional engine capability for
// resolving internal message IDs to Gmail IDs. SQLite/DuckDB engines
// implement it; the daemonclient HTTP engine does not need to.
type deletionMessageIDResolver interface {
	GetDeletionTargetsByMessageIDs(ctx context.Context, ids []int64) ([]query.DeletionTarget, error)
}

// DeletionManifestLister lists staged deletion manifests. Implemented by
// the serve daemon's store adapter; status "" means all statuses.
type DeletionManifestLister interface {
	ListDeletionManifests(ctx context.Context, status deletion.Status) ([]*deletion.Manifest, error)
}

// DeletionManifestCanceller resolves and cancels staged deletion
// manifests. GetDeletionManifest returns the directory-derived status;
// not-found errors wrap deletion.ErrManifestNotFound.
type DeletionManifestCanceller interface {
	GetDeletionManifest(ctx context.Context, id string) (*deletion.Manifest, deletion.Status, error)
	CancelDeletionManifest(ctx context.Context, id string) error
}

// StageDeletionFilter selects messages to stage. All fields optional,
// but the effective request must contain at least one criterion.
type StageDeletionFilter struct {
	Sender        string `json:"sender,omitempty"`
	SenderName    string `json:"sender_name,omitempty"`
	Recipient     string `json:"recipient,omitempty"`
	RecipientName string `json:"recipient_name,omitempty"`
	Domain        string `json:"domain,omitempty"`
	Label         string `json:"label,omitempty"`
	ListID        string `json:"list_id,omitempty"`
	SourceID      *int64 `json:"source_id,omitzero" nullable:"false"`
	After         string `json:"after,omitempty"`
	Before        string `json:"before,omitempty"`
}

func (f *StageDeletionFilter) isEmpty() bool {
	return f == nil || (f.Sender == "" && f.SenderName == "" && f.Recipient == "" &&
		f.RecipientName == "" && f.Domain == "" && f.Label == "" && f.ListID == "" &&
		f.SourceID == nil && f.After == "" && f.Before == "")
}

func (f *StageDeletionFilter) toMessageFilter() (query.MessageFilter, *apiwire.HTTPError) {
	var mf query.MessageFilter
	mf.Sender = f.Sender
	mf.SenderName = f.SenderName
	mf.Recipient = f.Recipient
	mf.RecipientName = f.RecipientName
	mf.Domain = f.Domain
	mf.Label = f.Label
	mf.ListID = f.ListID
	mf.SourceID = f.SourceID
	if f.After != "" {
		ts, err := apiwire.ParseTime(f.After)
		if err != nil {
			return mf, apiwire.NewHTTPError(http.StatusBadRequest, "invalid_date",
				fmt.Sprintf("filter field %q must be an RFC3339 or YYYY-MM-DD date, got %q", "after", f.After))
		}
		mf.After = &ts
	}
	if f.Before != "" {
		ts, err := apiwire.ParseTime(f.Before)
		if err != nil {
			return mf, apiwire.NewHTTPError(http.StatusBadRequest, "invalid_date",
				fmt.Sprintf("filter field %q must be an RFC3339 or YYYY-MM-DD date, got %q", "before", f.Before))
		}
		mf.Before = &ts
	}
	return mf, nil
}

// StageDeletionRequest is the POST /api/v1/deletions body.
type StageDeletionRequest struct {
	Filter         *StageDeletionFilter `json:"filter,omitzero" nullable:"false"`
	MessageIDs     []int64              `json:"message_ids,omitempty"`
	Selection      *ExploreSelection    `json:"selection,omitzero" nullable:"false"`
	OperationToken string               `json:"operation_token,omitempty"`
	Description    string               `json:"description,omitempty"`
	DryRun         bool                 `json:"dry_run,omitzero"`
}

// StageDeletionResponse covers both dry-run (200) and create (201).
// MessageCount is the staged subset. MatchedCount and SkippedCount are
// reported for reviewed selections and explicit ID lists.
type StageDeletionResponse struct {
	DryRun         bool                      `json:"dry_run"`
	MessageCount   int                       `json:"message_count"`
	MatchedCount   int                       `json:"matched_count,omitzero"`
	SkippedCount   int                       `json:"skipped_count,omitzero"`
	Account        string                    `json:"account,omitempty"`
	SampleGmailIDs []string                  `json:"sample_gmail_ids,omitempty"`
	ID             string                    `json:"id,omitempty"`
	Status         string                    `json:"status,omitempty"`
	Source         *deletion.SourceReference `json:"source,omitzero" nullable:"false"`
}

// DeletionManifestSummary is one row of GET /api/v1/deletions.
type DeletionManifestSummary struct {
	Succeeded    *int      `json:"succeeded,omitempty"`
	ID           string    `json:"id"`
	Status       string    `json:"status"`
	CreatedAt    time.Time `json:"created_at"`
	CreatedBy    string    `json:"created_by"`
	Description  string    `json:"description"`
	Account      string    `json:"account,omitempty"`
	MessageCount int       `json:"message_count"`
}

// ListDeletionsResponse is the GET /api/v1/deletions body.
type ListDeletionsResponse struct {
	Manifests []DeletionManifestSummary `json:"manifests"`
}

type DeletionManifestDetail struct {
	ID           string                    `json:"id"`
	Status       string                    `json:"status"`
	CreatedAt    time.Time                 `json:"created_at"`
	CreatedBy    string                    `json:"created_by"`
	Description  string                    `json:"description"`
	Account      string                    `json:"account,omitempty"`
	MessageCount int                       `json:"message_count"`
	Summary      *deletion.Summary         `json:"summary,omitzero" nullable:"false"`
	Execution    *deletion.Execution       `json:"execution,omitzero" nullable:"false"`
	Source       *deletion.SourceReference `json:"source,omitzero" nullable:"false"`
}

// CancelDeletionResponse is the DELETE /api/v1/deletions/{id} body.
type CancelDeletionResponse struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

func (s *Server) handleStageDeletion(w http.ResponseWriter, r *http.Request) {
	if s.queryEngineForContext(r.Context()) == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "engine_unavailable", "Query engine not available")
		return
	}
	saver, ok := s.store.(CLIDeletionManifestSaver)
	if !ok {
		apiwire.WriteHTTPError(w, cliStoreUnavailableError())
		return
	}

	// Reject unknown fields: a typo in a narrowing filter key would
	// otherwise be silently dropped while a remaining broad criterion
	// stages far more messages than intended.
	dec := jsontext.NewDecoder(r.Body, json.RejectUnknownMembers(true))

	var req StageDeletionRequest
	if err := json.UnmarshalDecode(dec, &req); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request",
			fmt.Sprintf("invalid JSON request body: %v", err))
		return
	}
	if !apiwire.RequireSingleJSONValue(w, dec, "invalid_request") {
		return
	}
	if req.Selection != nil && (!req.Filter.isEmpty() || len(req.MessageIDs) > 0) {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", "selection cannot be combined with filter or message_ids")
		return
	}
	if req.Filter.isEmpty() && len(req.MessageIDs) == 0 {
		if req.Selection == nil {
			apiwire.WriteError(w, http.StatusBadRequest, "empty_filter",
				"At least one filter criterion or message_ids entry is required; staging the entire archive is not supported")
			return
		}
	}
	if req.Selection == nil && !req.Filter.isEmpty() && !req.DryRun {
		apiwire.WriteError(w, http.StatusPreconditionRequired, "preflight_required",
			"Deletion staging requires the exact selection and operation token returned by preflight")
		return
	}

	var targets []query.DeletionTarget
	var claim *deletionOperationClaim
	var matched int
	if req.Selection != nil {
		var ok bool
		targets, claim, matched, ok = s.resolveAuthorizedDeletionSelection(w, r, *req.Selection, req.OperationToken)
		if !ok {
			return
		}
	} else {
		var httpErr *apiwire.HTTPError
		targets, httpErr = s.resolveStageDeletionTargets(r.Context(), &req)
		if httpErr != nil {
			apiwire.WriteHTTPError(w, httpErr)
			return
		}
		if req.Filter.isEmpty() {
			// The resolver returns each message once, even for repeated IDs.
			matched = len(slices.Compact(slices.Sorted(slices.Values(req.MessageIDs))))
		}
	}
	if len(targets) == 0 {
		if matched > 0 {
			apiwire.WriteError(w, http.StatusBadRequest, "no_messages_matched",
				fmt.Sprintf("Skipped %d: not found, already deleted, or not deletable from their source (such as chats, meetings, or mail from other sources)", matched))
			return
		}
		apiwire.WriteError(w, http.StatusBadRequest, "no_messages_matched", "No messages matched the given criteria")
		return
	}

	source, httpErr := sourceReferenceForTargets(targets)
	if httpErr != nil {
		apiwire.WriteHTTPError(w, httpErr)
		return
	}
	account := source.Identifier
	gmailIDs := deletion.SourceMessageIDs(targets)

	if req.DryRun {
		sample := gmailIDs
		if len(sample) > stageDeletionSampleSize {
			sample = sample[:stageDeletionSampleSize]
		}
		apiwire.WriteJSON(w, http.StatusOK, StageDeletionResponse{
			DryRun:         true,
			MessageCount:   len(gmailIDs),
			MatchedCount:   matched,
			SkippedCount:   max(matched-len(gmailIDs), 0),
			Account:        account,
			Source:         source,
			SampleGmailIDs: sample,
		})
		return
	}

	description := strings.TrimSpace(req.Description)
	if description == "" {
		description = "staged via API"
	}
	manifest := deletion.NewManifestForSource(description, gmailIDs, *source)
	manifest.CreatedBy = "api"
	manifest.Filters = manifestFiltersFromRequest(req.Filter)
	// delete-staged selects the mailbox to execute against from
	// Filters.Account; without it an API-staged manifest cannot be
	// executed (or worse, could be forced onto the wrong account with
	// --account).
	manifest.Filters.Account = account
	raw, err := json.Marshal(req, json.Deterministic(true))
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", "request is not serializable")
		return
	}
	manifest.RawFilter = raw

	// All deterministic validation is done; claim the one-shot token
	// only now, immediately before persistence. Reservation (not
	// deletion) keeps concurrent reuse of the token impossible while
	// still allowing a retry if persistence fails below.
	if claim != nil {
		if !claim.reserve() {
			apiwire.WriteError(w, http.StatusConflict, "operation_token_invalid",
				"Deletion preflight was already used or expired; run preflight again")
			return
		}
	}
	if err := saver.SaveCLIDeletionManifest(r.Context(), manifest); err != nil {
		if claim != nil {
			claim.rollback()
		}
		s.logger.Error("failed to save staged deletion manifest", "id", manifest.ID, "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "stage_deletion_failed", "Failed to save deletion manifest")
		return
	}
	if claim != nil {
		claim.commit()
	}
	apiwire.WriteJSON(w, http.StatusCreated, StageDeletionResponse{
		MessageCount: len(gmailIDs),
		MatchedCount: matched,
		SkippedCount: max(matched-len(gmailIDs), 0),
		Account:      account,
		ID:           manifest.ID,
		Status:       string(manifest.Status),
		Source:       source,
	})
}

func sourceReferenceForTargets(targets []query.DeletionTarget) (*deletion.SourceReference, *apiwire.HTTPError) {
	source, err := deletion.SourceReferenceForTargets(targets)
	switch {
	case err == nil:
		return &source, nil
	case errors.Is(err, deletion.ErrNoDeletionTargets):
		return nil, apiwire.NewHTTPError(http.StatusConflict, "source_resolution_conflict", "selection has no deletion targets")
	case errors.Is(err, deletion.ErrIncompleteDeletionSource):
		return nil, apiwire.NewHTTPError(http.StatusConflict, "source_resolution_conflict", "selected message has incomplete source provenance")
	case errors.Is(err, deletion.ErrMultipleDeletionSources):
		return nil, apiwire.NewHTTPError(http.StatusBadRequest, "multi_account_selection",
			"selection spans multiple sources; scope the request with filter.source_id or stage each source separately")
	default:
		return nil, apiwire.NewHTTPError(http.StatusConflict, "source_resolution_conflict", err.Error())
	}
}

// deletionOperationClaim defers one-shot consumption of a preflight
// operation token until the staged manifest has persisted. reserve
// atomically claims the grant (concurrent requests with the same token
// fail immediately), commit invalidates it permanently, and rollback
// restores it so a failed persistence attempt can be retried.
type deletionOperationClaim struct {
	state         *exploreServerState
	token         string
	selectionHash string
}

func (c *deletionOperationClaim) reserve() bool {
	_, ok := c.state.reserveOperation(c.token, c.selectionHash)
	return ok
}

func (c *deletionOperationClaim) commit() { c.state.commitOperation(c.token) }

func (c *deletionOperationClaim) rollback() { c.state.rollbackOperation(c.token) }

// requireCompleteSearchIndex refuses to choose deletion targets by text while
// messages may be missing from the full-text index. A message that is not
// indexed also escapes an excluded word, so it would be staged by mistake.
func (s *Server) requireCompleteSearchIndex(w http.ResponseWriter, r *http.Request) bool {
	cliStore, apiErr := s.cliStore()
	if apiErr != nil {
		apiwire.WriteHTTPError(w, apiErr)
		return false
	}
	if s.ensureCLISearchIndexAsync(bindCLIStoreContext(r.Context(), cliStore), true) == "" {
		return true
	}
	writeIncompleteSearchIndex(w)
	return false
}

func writeIncompleteSearchIndex(w http.ResponseWriter) {
	apiwire.WriteError(w, http.StatusConflict, "search_index_incomplete",
		"The full-text search index is still being checked or rebuilt, so this search could choose the wrong messages. Try again when it finishes. If this does not go away, look for an index error in the daemon log.")
}

// watchSearchIndex returns a function that reports whether the full-text index
// was complete when the watch began and has not been rebuilt since.
func (s *Server) watchSearchIndex() func() bool {
	generation := s.ftsRebuildGen.Load()
	complete := generation%2 == 0 && s.ftsIndexComplete.Load()
	return func() bool { return complete && generation == s.ftsRebuildGen.Load() }
}

// resolveAuthorizedDeletionSelection validates the reviewed selection
// against the preflight grant without consuming it; the returned claim
// lets the caller reserve/commit/rollback the token around manifest
// persistence. The returned targets are the deletable subset of the
// reviewed match set, and the returned count is the full match set so the
// caller can report what was left out.
func (s *Server) resolveAuthorizedDeletionSelection(
	w http.ResponseWriter,
	r *http.Request,
	selection ExploreSelection,
	token string,
) ([]query.DeletionTarget, *deletionOperationClaim, int, bool) {
	if token == "" {
		apiwire.WriteError(w, http.StatusPreconditionRequired, "preflight_required",
			"operation_token from deletion preflight is required")
		return nil, nil, 0, false
	}
	if selection.Mode != "explicit" && selection.Mode != "all_matching" {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_selection", "selection mode must be explicit or all_matching")
		return nil, nil, 0, false
	}
	predicate, err := s.prepareResolvedExplorePredicate(r.Context(), selection.Predicate)
	if err != nil {
		s.writeExploreFilterError(w, err, "invalid_selection_predicate")
		return nil, nil, 0, false
	}
	if selection.CacheRevision == "" {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_selection", "cache_revision is required")
		return nil, nil, 0, false
	}
	if predicate.request.SearchMode == exploreSearchModeSemantic || predicate.request.SearchMode == exploreSearchModeHybrid {
		if selection.CandidateSnapshotID == "" {
			apiwire.WriteError(w, http.StatusBadRequest, "candidate_snapshot_required",
				"Semantic and hybrid deletion staging require the server-issued candidate snapshot")
			return nil, nil, 0, false
		}
		predicate.request.CandidateSnapshotID = selection.CandidateSnapshotID
	}
	// Rows picked one by one do not depend on what the index is missing.
	parsed := search.ParseWithOR(predicate.request.Query, predicate.request.SearchMode == exploreSearchModeFullText)
	usesIndex := selection.Mode == "all_matching" && parsed.HasAnyTextTerms()
	if predicate.request.SearchMode == exploreSearchModeSemantic {
		// Ranking by meaning uses the index only to leave out excluded words.
		usesIndex = usesIndex && len(parsed.Exclude.TextTerms) > 0
	}
	usesIndex = usesIndex && predicate.request.SearchMode != ""
	if usesIndex && !s.requireCompleteSearchIndex(w, r) {
		return nil, nil, 0, false
	}
	indexIntact := s.watchSearchIndex()
	searchSpec, _, resolved := s.resolveExploreSearchWith(r.Context(), w, predicate.request, usesIndex)
	if !resolved || !requireCompleteCandidatePool(w, searchSpec) {
		return nil, nil, 0, false
	}
	if usesIndex && !indexIntact() {
		writeIncompleteSearchIndex(w)
		return nil, nil, 0, false
	}
	predicate.query.Search = searchSpec
	selectionRequest := query.ExploreSelectionRequest{
		Explore: predicate.query, ExcludedKeys: selection.Exclusions, IncludeDeletableMessageIDs: true,
	}
	if selection.Mode == "explicit" {
		if selection.RowKeys == nil {
			apiwire.WriteError(w, http.StatusBadRequest, "invalid_selection", "explicit selection requires row_keys")
			return nil, nil, 0, false
		}
		selectionRequest.IncludedKeys = selection.RowKeys
	}
	engine := s.queryEngineForContext(r.Context())
	analyzer, ok := engine.(query.Explorer)
	if !ok {
		s.writeExploreUnavailable(r.Context(), w, cachepub.CacheAbsent)
		return nil, nil, 0, false
	}
	stats, err := analyzer.ExploreSelectionStats(r.Context(), selectionRequest)
	if err != nil {
		s.writeExploreError(r.Context(), w, err)
		return nil, nil, 0, false
	}
	if selection.CacheRevision != stats.CacheRevision {
		apiwire.WriteError(w, http.StatusConflict, "archive_revision_changed", "The committed analytical cache changed; run preflight again")
		return nil, nil, 0, false
	}
	if searchSpec.Mode != query.SearchNone && !sameSearchProvenance(selection.SearchProvenance, stats.SearchProvenance) {
		apiwire.WriteError(w, http.StatusConflict, "search_revision_changed", "The search index revision changed; run preflight again")
		return nil, nil, 0, false
	}
	selectionHash := hashCanonicalValue(&selection, false)
	state := s.exploreState
	if state == nil {
		apiwire.WriteError(w, http.StatusConflict, "operation_token_invalid", "Deletion preflight expired; run preflight again")
		return nil, nil, 0, false
	}
	grant, authorized := state.operation(token, selectionHash)
	if !authorized || grant.Revision != stats.CacheRevision || grant.Count != stats.Count {
		apiwire.WriteError(w, http.StatusConflict, "operation_token_invalid", "Deletion preflight expired or no longer matches; run preflight again")
		return nil, nil, 0, false
	}
	if stats.Count == 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "no_messages_matched", "No messages matched the reviewed selection")
		return nil, nil, 0, false
	}
	// A mixed selection stages its deletable subset instead of failing as a
	// whole. Only a selection with nothing deletable is a dead end.
	if stats.DeletableCount == 0 {
		apiwire.WriteError(w, http.StatusConflict, "selection_not_deletable",
			"No item in the reviewed selection can be deleted from its source")
		return nil, nil, 0, false
	}
	resolver, ok := engine.(deletionMessageIDResolver)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "engine_unavailable",
			"selection deletion staging is not supported by this query engine")
		return nil, nil, 0, false
	}
	targets, err := resolver.GetDeletionTargetsByMessageIDs(r.Context(), stats.DeletableMessageIDs)
	if err != nil {
		s.logger.Error("stage deletion selection resolution failed", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Gmail ID query failed")
		return nil, nil, 0, false
	}
	if int64(len(targets)) != stats.DeletableCount {
		apiwire.WriteError(w, http.StatusConflict, "selection_changed",
			"The reviewed selection changed before staging; run preflight again")
		return nil, nil, 0, false
	}
	claim := &deletionOperationClaim{state: state, token: token, selectionHash: selectionHash}
	return targets, claim, int(stats.Count), true
}

// resolveStageDeletionTargets unions filter-resolved and explicitly selected
// rows without flattening away source provenance.
func (s *Server) resolveStageDeletionTargets(ctx context.Context, req *StageDeletionRequest) ([]query.DeletionTarget, *apiwire.HTTPError) {
	engine := s.queryEngineForContext(ctx)
	var out []query.DeletionTarget
	seen := make(map[int64]struct{})
	appendTargets := func(targets []query.DeletionTarget) {
		for _, target := range targets {
			if _, dup := seen[target.MessageID]; dup {
				continue
			}
			seen[target.MessageID] = struct{}{}
			out = append(out, target)
		}
	}

	if !req.Filter.isEmpty() {
		mf, httpErr := req.Filter.toMessageFilter()
		if httpErr != nil {
			return nil, httpErr
		}
		targets, err := engine.GetDeletionTargetsByFilter(ctx, mf)
		if err != nil {
			s.logger.Error("stage deletion filter query failed", "error", err)
			return nil, apiwire.NewHTTPError(http.StatusInternalServerError, "internal_error", "Gmail ID query failed")
		}
		appendTargets(targets)
	}
	if len(req.MessageIDs) > 0 {
		resolver, ok := engine.(deletionMessageIDResolver)
		if !ok {
			return nil, apiwire.NewHTTPError(http.StatusServiceUnavailable, "engine_unavailable",
				"message_ids staging is not supported by this query engine")
		}
		targets, err := resolver.GetDeletionTargetsByMessageIDs(ctx, req.MessageIDs)
		if err != nil {
			s.logger.Error("stage deletion message-id query failed", "error", err)
			return nil, apiwire.NewHTTPError(http.StatusInternalServerError, "internal_error", "Gmail ID query failed")
		}
		appendTargets(targets)
	}
	return out, nil
}

func (s *Server) handleListDeletions(w http.ResponseWriter, r *http.Request) {
	lister, ok := s.store.(DeletionManifestLister)
	if !ok {
		apiwire.WriteHTTPError(w, cliStoreUnavailableError())
		return
	}
	var status deletion.Status
	if raw := r.URL.Query().Get("status"); raw != "" {
		status = deletion.Status(raw)
		if !deletion.IsValidStatus(status) {
			apiwire.WriteError(w, http.StatusBadRequest, "invalid_status",
				"status must be one of pending, in_progress, completed, failed, cancelled")
			return
		}
	}
	manifests, err := lister.ListDeletionManifests(r.Context(), status)
	if err != nil {
		s.logger.Error("failed to list deletion manifests", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "list_deletions_failed", "Failed to list deletion manifests")
		return
	}
	summaries := make([]DeletionManifestSummary, 0, len(manifests))
	for _, m := range manifests {
		summary := DeletionManifestSummary{
			ID:           m.ID,
			Status:       string(m.Status),
			CreatedAt:    m.CreatedAt,
			CreatedBy:    m.CreatedBy,
			Description:  m.Description,
			Account:      m.Filters.Account,
			MessageCount: len(m.GmailIDs),
		}
		if m.Status == deletion.StatusFailed && m.Execution != nil {
			summary.Succeeded = &m.Execution.Succeeded
		}
		summaries = append(summaries, summary)
	}
	sort.SliceStable(summaries, func(i, j int) bool {
		return summaries[i].CreatedAt.After(summaries[j].CreatedAt)
	})
	apiwire.WriteJSON(w, http.StatusOK, ListDeletionsResponse{Manifests: summaries})
}

func (s *Server) handleGetDeletion(w http.ResponseWriter, r *http.Request) {
	canceller, ok := s.store.(DeletionManifestCanceller)
	if !ok {
		apiwire.WriteHTTPError(w, cliStoreUnavailableError())
		return
	}
	id := r.PathValue("id")
	if err := deletion.ValidateManifestID(id); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_manifest_id", err.Error())
		return
	}
	manifest, status, err := canceller.GetDeletionManifest(r.Context(), id)
	if errors.Is(err, deletion.ErrManifestNotFound) {
		apiwire.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("deletion manifest %q not found", id))
		return
	}
	if err != nil {
		s.logger.Error("failed to load deletion manifest", "id", id, "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to load deletion manifest")
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, DeletionManifestDetail{
		ID: manifest.ID, Status: string(status), CreatedAt: manifest.CreatedAt,
		CreatedBy: manifest.CreatedBy, Description: manifest.Description,
		Account: manifest.Filters.Account, MessageCount: len(manifest.GmailIDs),
		Summary: manifest.Summary, Execution: manifest.Execution, Source: manifest.Source,
	})
}

func (s *Server) handleCancelDeletion(w http.ResponseWriter, r *http.Request) {
	canceller, ok := s.store.(DeletionManifestCanceller)
	if !ok {
		apiwire.WriteHTTPError(w, cliStoreUnavailableError())
		return
	}
	id := r.PathValue("id")
	if err := deletion.ValidateManifestID(id); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_manifest_id", err.Error())
		return
	}
	_, status, err := canceller.GetDeletionManifest(r.Context(), id)
	if errors.Is(err, deletion.ErrManifestNotFound) {
		apiwire.WriteError(w, http.StatusNotFound, "not_found", fmt.Sprintf("deletion manifest %q not found", id))
		return
	}
	if err != nil {
		s.logger.Error("failed to load deletion manifest", "id", id, "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to load deletion manifest")
		return
	}
	if status != deletion.StatusPending && status != deletion.StatusInProgress && status != deletion.StatusFailed {
		apiwire.WriteError(w, http.StatusConflict, "not_cancellable",
			fmt.Sprintf("deletion manifest %q has status %q and cannot be cancelled", id, status))
		return
	}
	if err := canceller.CancelDeletionManifest(r.Context(), id); err != nil {
		s.logger.Error("failed to cancel deletion manifest", "id", id, "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "cancel_deletion_failed", "Failed to cancel deletion manifest")
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, CancelDeletionResponse{ID: id, Status: string(deletion.StatusCancelled)})
}

// manifestFiltersFromRequest maps the request fields that
// deletion.Filters can represent; RawFilter preserves the rest.
func manifestFiltersFromRequest(f *StageDeletionFilter) deletion.Filters {
	var out deletion.Filters
	if f == nil {
		return out
	}
	if f.Sender != "" {
		out.Senders = []string{f.Sender}
	}
	if f.Domain != "" {
		out.SenderDomains = []string{f.Domain}
	}
	if f.Recipient != "" {
		out.Recipients = []string{f.Recipient}
	}
	if f.Label != "" {
		out.Labels = []string{f.Label}
	}
	if f.ListID != "" {
		out.ListIDs = []string{f.ListID}
	}
	out.After = f.After
	out.Before = f.Before
	return out
}
